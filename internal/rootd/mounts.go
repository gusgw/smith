package rootd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"smith/internal/engine"
	"smith/internal/grants"
	"smith/internal/name"
)

// The folders and hidden paths of an agent are mounts in its box, made by
// path, while the agent may write in some of the folders the paths lead
// through. Two things keep a path meaning what the owner meant.
//
// Every folder between a writable granted folder and a path granted or
// hidden inside it is an anchor: it is mounted on itself in the box, because
// the kernel renames and removes no mount point. Otherwise the agent could
// rename the folder above a hidden file, and the file would be open at the
// next start; or put a link in a granted folder's place, and the next start
// would mount what the link leads to.
//
// And no path is mounted that leads through a link made where an agent can
// write, since a mount follows links on the host, as root (realPath).

// folder is a folder an agent is given, and whether read-only.
type folder struct {
	path     string
	readOnly bool
}

// within reports whether path lies inside a folder, and is not the folder.
func within(dir, path string) bool {
	return path != dir && strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

// folders are the agent's own folder and those granted to it.
func folders(a Agent, all []grants.Grant) []folder {
	out := []folder{{path: a.Folder}}
	for _, g := range all {
		if g.Kind == "bind" {
			f := folder{g.Folder(), strings.HasSuffix(g.Value, ":ro")}
			if f.path == a.Folder {
				out[0] = f
				continue
			}
			out = append(out, f)
		}
	}
	return out
}

// holder is the innermost of an agent's folders that a path lies inside.
func holder(a Agent, all []grants.Grant, path string) (folder, bool) {
	var best folder
	for _, f := range folders(a, all) {
		if within(f.path, path) && len(f.path) > len(best.path) {
			best = f
		}
	}
	return best, best.path != ""
}

// granted is a grant's path, if it is one of a folder or of a hidden path.
func granted(g grants.Grant) string {
	switch g.Kind {
	case "bind":
		return g.Folder()
	case "hide":
		return g.Value
	}
	return ""
}

// anchors are the folders above the paths granted and hidden in gs that the
// agent could otherwise rename, each before those inside it. all are the
// agent's grants, which say where it may write.
func anchors(a Agent, all, gs []grants.Grant) []string {
	var out []string
	for _, g := range gs {
		path := granted(g)
		if path == "" {
			continue
		}
		in, ok := holder(a, all, path)
		if !ok || in.readOnly {
			continue
		}
		for d := filepath.Dir(path); within(in.path, d); d = filepath.Dir(d) {
			out = append(out, d)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// inside is a grant whose path lies inside path, if there is one.
func inside(all []grants.Grant, path string) (grants.Grant, bool) {
	for _, g := range all {
		if p := granted(g); p != "" && within(path, p) {
			return g, true
		}
	}
	return grants.Grant{}, false
}

// writable are the folders in which some agent may write, by their real
// paths. An agent's folder may lie inside another agent's.
func (s *Server) writable() []string {
	var out []string
	entries, _ := os.ReadDir(filepath.Join(s.StateDir, "agents"))
	for _, e := range entries {
		a, err := s.readAgent(e.Name())
		if err != nil {
			continue
		}
		all, _ := s.record(a.Name).Read()
		for _, f := range folders(*a, all) {
			if real, err := filepath.EvalSymlinks(f.path); err == nil && !f.readOnly {
				out = append(out, real)
			}
		}
	}
	return out
}

// realPath follows the links in a path as the owner made them, and refuses
// one that lies where an agent can write and so may be the agent's work.
func (s *Server) realPath(path string) (string, error) {
	return realPath(s.writable(), path, 0)
}

func realPath(writable []string, path string, links int) (string, error) {
	at := "/"
	for _, part := range strings.Split(filepath.Clean(path), "/") {
		if part == "" {
			continue
		}
		next := filepath.Join(at, part)
		fi, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			at = next
			continue
		}
		if slices.ContainsFunc(writable, func(w string) bool { return at == w || within(w, at) }) {
			return "", fmt.Errorf("%s leads through the link %s, in a folder where an agent can write and may have made it", path, next)
		}
		if links++; links > 40 {
			return "", fmt.Errorf("%s leads through too many links", path)
		}
		to, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(to) {
			to = filepath.Join(at, to)
		}
		if at, err = realPath(writable, to, links); err != nil {
			return "", err
		}
	}
	return at, nil
}

// bindLive mounts a host path in a running box, and makes sure that what
// was mounted is what the path led to: the agent runs, and may change its
// folders meanwhile. An agent that swapped the path for another has the
// wrong thing mounted for a moment, and its box is stopped.
func (s *Server) bindLive(ctx context.Context, agent, source, target string, readOnly bool) error {
	real, err := s.realPath(source)
	if err != nil {
		return err
	}
	err = s.Engine.BindExact(ctx, name.Machine(agent), real, target, readOnly)
	if errors.Is(err, engine.ErrSwapped) {
		log.Printf("stopping the box of %s: %v", agent, err)
		s.Engine.Stop(ctx, name.BoxUnit(agent))
		return fmt.Errorf("%v, so the box was stopped", err)
	}
	return err
}

// anchorLive mounts the anchors a new grant needs in a running box, but for
// those that the agent's other grants have there already.
func (s *Server) anchorLive(ctx context.Context, a Agent, all []grants.Grant, g grants.Grant) error {
	others := slices.DeleteFunc(slices.Clone(all), func(x grants.Grant) bool { return x == g })
	have := anchors(a, all, others)
	for _, d := range anchors(a, all, []grants.Grant{g}) {
		if slices.Contains(have, d) {
			continue
		}
		if err := s.bindLive(ctx, a.Name, d, d, false); err != nil {
			return err
		}
	}
	return nil
}

// applyFolderLive gives a running box a folder, takes one away, or changes
// its mode: replaced says that the folder was granted with the other. A
// folder with another grant inside it is not changed while the box runs:
// for a moment, what is hidden there would be open, and what is read-only
// there could be written.
func (s *Server) applyFolderLive(ctx context.Context, d *deeds, a Agent, all []grants.Grant, g grants.Grant, add, replaced bool) error {
	path := g.Folder()
	if in, ok := inside(all, path); ok {
		return fmt.Errorf("%s lies inside %s", in, path)
	}
	if d.looking() {
		return nil
	}
	if !add || replaced {
		if err := s.Engine.Unbind(ctx, name.Machine(a.Name), path); err != nil {
			return err
		}
	}
	if !add {
		return nil
	}
	if err := s.anchorLive(ctx, a, all, g); err != nil {
		return err
	}
	return s.bindLive(ctx, a.Name, path, path, strings.HasSuffix(g.Value, ":ro"))
}

// applyHideLive covers a path in a running box, or uncovers it.
func (s *Server) applyHideLive(ctx context.Context, a Agent, all []grants.Grant, g grants.Grant, add bool) error {
	path := g.Value
	if add {
		if err := s.anchorLive(ctx, a, all, g); err != nil {
			return err
		}
		return s.cover(ctx, a.Name, path)
	}
	// The cover is taken off, unless no grant gives the path any more: the
	// folder it lies in may still be in the box, where a revoke waits for
	// the next start. A cover from the box's own start stays, and the path
	// is mounted over it, with its folder's mode; that would lay it over
	// what is granted or hidden inside it, too.
	in, ok := holder(a, all, path)
	if !ok {
		return nil
	}
	if s.Engine.Unbind(ctx, name.Machine(a.Name), path) == nil {
		return nil
	}
	if other, ok := inside(all, path); ok {
		return fmt.Errorf("%s lies inside %s", other, path)
	}
	return s.bindLive(ctx, a.Name, path, path, in.readOnly)
}
