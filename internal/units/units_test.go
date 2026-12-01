package units

import (
	"strings"
	"testing"

	"smith/internal/name"
)

func TestUnitsFollowTheName(t *testing.T) {
	saved := name.Name
	defer func() { name.Name = saved }()
	name.Name = "other"
	files := Files("/usr/lib/other")
	for _, f := range []string{"otherd.socket", "otherd.service", "other-matrix@.socket", "other-matrix@.service",
		"other-bridge@.service", "other-agent@.service"} {
		if _, ok := files[f]; !ok {
			t.Errorf("no %s", f)
		}
	}
	km := files["other-matrix@.service"]
	for _, want := range []string{"User=other-k-%i", "LoadCredential=passphrase:/var/lib/other/agents/%i/passphrase",
		"ExecStart=/usr/lib/other/other-matrix run", "RestartPreventExitStatus=74 75 77 78", "NoNewPrivileges=yes"} {
		if !strings.Contains(km, want) {
			t.Errorf("key holder unit lacks %q:\n%s", want, km)
		}
	}
	sock := files["other-matrix@.socket"]
	if !strings.Contains(sock, "SocketUser=other-k-%i") || !strings.Contains(sock, "SocketGroup=other-b-%i") ||
		!strings.Contains(sock, "ListenStream=/run/other/agents/%i/keyholder.sock") {
		t.Errorf("key holder socket:\n%s", sock)
	}
	if b := files["other-bridge@.service"]; !strings.Contains(b, "LoadCredential=opencode-password:/run/other/agents/%i/opencode-password") {
		t.Errorf("bridge unit:\n%s", b)
	}
	user := UserFiles("/usr/lib/other")["other-ssh@.service"]
	if !strings.Contains(user, "ExecStart=/usr/lib/other/other-ssh %i") || !strings.Contains(user, "WantedBy=default.target") {
		t.Errorf("ssh filter unit:\n%s", user)
	}
	if SSHDir("alice") != "/run/other/ssh/alice" || SSHUnit("alice") != "other-ssh@alice.service" {
		t.Errorf("ssh names %s %s", SSHDir("alice"), SSHUnit("alice"))
	}
	files["other-ssh@.service"] = user
	for f, text := range files {
		if strings.Contains(text, saved) {
			t.Errorf("%s still names %s", f, saved)
		}
	}
}
