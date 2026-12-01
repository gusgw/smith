// Command rootcall sends one request to the root service and prints the
// answer, for tests before the command line exists.
//
//	rootcall SOCKET OP [AGENT [KIND VALUE | FOLDER]]
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"smith/internal/rootd"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: rootcall SOCKET OP [AGENT [KIND VALUE | FOLDER]]")
		os.Exit(2)
	}
	r := rootd.Request{Op: os.Args[2]}
	if len(os.Args) > 3 {
		r.Agent = os.Args[3]
	}
	switch {
	case len(os.Args) == 5:
		r.Folder = os.Args[4]
	case len(os.Args) == 6:
		r.Kind, r.Value = os.Args[4], os.Args[5]
	}
	resp, err := rootd.Call(os.Args[1], r)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	b, _ := json.Marshal(resp)
	fmt.Println(string(b))
	if !resp.OK {
		os.Exit(1)
	}
}
