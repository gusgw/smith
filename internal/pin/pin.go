// Package pin holds the OpenCode release the program is built and tested
// against, so that setup can download and check it. The file
// opencode.pin is the one place the version, address and checksum are
// written; scripts/fetch-opencode.sh reads it too.
package pin

import (
	_ "embed"
	"strconv"
	"strings"
)

//go:embed opencode.pin
var file string

// OpenCode is the pinned release.
var OpenCode = parse(file)

// Release is a pinned download.
type Release struct {
	Version string
	URL     string
	SHA256  string
	// Size is the download's size in bytes, where the pin gives it.
	Size int64
}

func parse(s string) Release {
	var r Release
	for _, l := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		switch k {
		case "VERSION":
			r.Version = v
		case "URL":
			r.URL = v
		case "SHA256":
			r.SHA256 = v
		case "SIZE":
			r.Size, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	return r
}
