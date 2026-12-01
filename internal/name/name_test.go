package name

import "testing"

func TestDerivedNamesFollowName(t *testing.T) {
	saved := Name
	defer func() { Name = saved }()
	Name = "other"
	cases := map[string]string{
		Command():                "other",
		RootService():            "otherd",
		Bridge():                 "other-bridge",
		SSHFilter():              "other-ssh",
		KeyHolder():              "other-matrix",
		Supervisor():             "other-supervisor",
		Group():                  "other",
		ConfigDir():              "/etc/other",
		ConfigFile():             "/etc/other/other.toml",
		StateDir():               "/var/lib/other",
		RuntimeDir():             "/run/other",
		BoxUnit("alice"):         "other-box@alice.service",
		Machine("alice"):         "other.alice",
		Unit(Bridge(), "alice"):  "other-bridge@alice.service",
		DeviceName("alice", "x"): "other alice (x)",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
