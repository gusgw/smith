// Package config reads the installation's one configuration file,
// name.ConfigFile, and reports every problem in it
// at once, in plain words, with what to do.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config is the installation's settings.
type Config struct {
	// Owner is the owner's Matrix id, such as @alice:example.org.
	Owner string `toml:"owner"`
	// Homeserver is the Matrix homeserver's address.
	Homeserver string   `toml:"homeserver"`
	Model      Model    `toml:"model"`
	OpenCode   OpenCode `toml:"opencode"`
}

// Model is the default model endpoint for agents.
type Model struct {
	Endpoint  string `toml:"endpoint"`   // an OpenAI-compatible address ending in /v1
	Name      string `toml:"name"`       // the model's name at the endpoint
	TokenFile string `toml:"token_file"` // the default token; empty if the endpoint needs none
}

// OpenCode is the pinned OpenCode release.
type OpenCode struct {
	Version string `toml:"version"`
	Binary  string `toml:"binary"`
}

// Problems is every problem found, together.
type Problems []string

func (p Problems) Error() string {
	return "the configuration has problems:\n- " + strings.Join(p, "\n- ")
}

var matrixID = regexp.MustCompile(`^@[a-z0-9._=/+-]+:[A-Za-z0-9.-]+(:[0-9]+)?$`)

// Read reads the file without checking it, so that set-up can offer its
// answers again. It returns nil when there is no file or it cannot be read.
func Read(path string) *Config {
	var c Config
	if _, err := toml.DecodeFile(path, &c); err != nil {
		return nil
	}
	return &c
}

// Load reads and checks the file. On any problem it returns Problems listing
// them all.
func Load(path string) (*Config, error) {
	var c Config
	md, err := toml.DecodeFile(path, &c)
	if errors.Is(err, os.ErrNotExist) {
		return nil, Problems{fmt.Sprintf("%s does not exist; run setup to write it", path)}
	}
	if err != nil {
		return nil, Problems{fmt.Sprintf("%s cannot be read: %v", path, err)}
	}
	var p Problems
	for _, k := range md.Undecoded() {
		p = append(p, fmt.Sprintf("%s: unknown setting %q; remove it or check its spelling", path, k.String()))
	}
	p = append(p, c.Check()...)
	if len(p) > 0 {
		return nil, p
	}
	return &c, nil
}

// Check returns every problem with the settings.
func (c *Config) Check() Problems {
	var p Problems
	if !matrixID.MatchString(c.Owner) {
		p = append(p, fmt.Sprintf("owner %q is not a Matrix id; write it as @name:server", c.Owner))
	}
	if !httpURL(c.Homeserver) {
		p = append(p, fmt.Sprintf("homeserver %q is not an http or https address", c.Homeserver))
	}
	if !httpURL(c.Model.Endpoint) {
		p = append(p, fmt.Sprintf("model.endpoint %q is not an http or https address", c.Model.Endpoint))
	} else if !strings.HasSuffix(strings.TrimRight(c.Model.Endpoint, "/"), "/v1") {
		p = append(p, fmt.Sprintf("model.endpoint %q should end in /v1, the OpenAI-compatible base", c.Model.Endpoint))
	}
	if c.Model.TokenFile != "" {
		if !filepath.IsAbs(c.Model.TokenFile) {
			p = append(p, fmt.Sprintf("model.token_file %q is not an absolute path", c.Model.TokenFile))
		} else if fi, err := os.Stat(c.Model.TokenFile); err != nil {
			p = append(p, fmt.Sprintf("model.token_file %s cannot be read: %v", c.Model.TokenFile, err))
		} else if fi.Mode().Perm()&0o077 != 0 {
			p = append(p, fmt.Sprintf("model.token_file %s can be read by others; chmod 600 it", c.Model.TokenFile))
		}
	}
	if c.OpenCode.Version == "" {
		p = append(p, "opencode.version is empty; setup writes the pinned version")
	}
	if c.OpenCode.Binary == "" || !filepath.IsAbs(c.OpenCode.Binary) {
		p = append(p, fmt.Sprintf("opencode.binary %q is not an absolute path; run setup to download OpenCode", c.OpenCode.Binary))
	} else if _, err := os.Stat(c.OpenCode.Binary); err != nil {
		p = append(p, fmt.Sprintf("opencode.binary %s is missing; run setup to download OpenCode", c.OpenCode.Binary))
	}
	return p
}

func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
