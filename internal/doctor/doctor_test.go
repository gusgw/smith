package doctor

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// machine stands in for a machine with the given files and systemd output.
func machine(files map[string]string, systemd string, nspawn bool, landlock int) System {
	return System{
		ReadFile: func(p string) ([]byte, error) {
			if s, ok := files[p]; ok {
				return []byte(s), nil
			}
			return nil, os.ErrNotExist
		},
		Run: func(name string, args ...string) ([]byte, error) {
			if systemd == "" {
				return nil, errors.New("not found")
			}
			return []byte(systemd), nil
		},
		LookPath: func(f string) (string, error) {
			if nspawn {
				return "/usr/bin/" + f, nil
			}
			return "", errors.New("not found")
		},
		Landlock: func() int { return landlock },
	}
}

var good = map[string]string{
	"/sys/fs/cgroup/cgroup.controllers":  "cpuset cpu io memory hugetlb pids rdma misc\n",
	"/proc/sys/user/max_user_namespaces": "63000\n",
	"/proc/self/status":                  "Name:\tx\nSeccomp:\t0\nSeccomp_filters:\t0\n",
}

func TestAGoodMachineHasNoProblems(t *testing.T) {
	fs := Machine(machine(good, "systemd 257 (257.9-1)\n+PAM +AUDIT\n", true, 7))
	if p := Problems(fs); len(p) != 0 {
		t.Fatalf("problems on a good machine: %+v", p)
	}
	if len(fs) != 6 || !strings.Contains(fs[0].What, "systemd 257") || !strings.Contains(fs[5].What, "Landlock, version 7") {
		t.Fatalf("findings %+v", fs)
	}
}

// Every problem is named at once, each with what fixes it.
func TestEveryProblemIsNamedWithItsFix(t *testing.T) {
	bad := map[string]string{
		"/sys/fs/cgroup/cgroup.controllers":  "cpuset io\n",
		"/proc/sys/user/max_user_namespaces": "0\n",
		"/proc/self/status":                  "Name:\tx\n",
	}
	p := Problems(Machine(machine(bad, "systemd 252 (252.39-1)\n", false, 3)))
	want := []string{"systemd 252 is too old", "systemd-nspawn is not installed", "lack the memory, cpu, pids",
		"user namespaces are switched off", "no system-call filtering", "Landlock is version 3"}
	if len(p) != len(want) || len(Blocking(p)) != len(want)-1 || !p[2].Warn {
		t.Fatalf("problems %+v", p)
	}
	for i, w := range want {
		if !strings.Contains(p[i].What, w) || p[i].Fix == "" {
			t.Errorf("problem %d: %+v, want %q with a fix", i, p[i], w)
		}
	}
	if p := Problems(Machine(machine(map[string]string{}, "", true, 0))); len(p) != 5 ||
		!strings.Contains(p[0].What, "systemd was not found") || !strings.Contains(p[1].What, "unified hierarchy") ||
		!strings.Contains(p[4].What, "Landlock is missing or switched off") {
		t.Fatalf("without systemd or control groups: %+v", p)
	}
}
