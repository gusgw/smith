// Command cmd runs the stand-in model endpoint for manual tests:
//
//	go run ./test/standin/cmd -listen 127.0.0.1:0 -script script.json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"

	"smith/test/standin"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:0", "address to listen on")
	model := flag.String("model", "standin", "model name to report")
	scriptPath := flag.String("script", "", "JSON script of replies")
	flag.Parse()
	var scr standin.Script
	if *scriptPath != "" {
		b, err := os.ReadFile(*scriptPath)
		if err != nil {
			log.Fatal(err)
		}
		if err := json.Unmarshal(b, &scr); err != nil {
			log.Fatal(err)
		}
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("http://%s/v1\n", ln.Addr())
	log.Fatal(http.Serve(ln, standin.New(*model, scr)))
}
