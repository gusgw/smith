package pin

import "testing"

func TestThePinIsComplete(t *testing.T) {
	if OpenCode.Version == "" || OpenCode.URL == "" || len(OpenCode.SHA256) != 64 {
		t.Fatalf("%+v", OpenCode)
	}
}
