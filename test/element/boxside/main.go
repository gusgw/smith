// Command boxside prints, for the tests in test/element, what OpenCode is
// run with in a box: its settings and its environment, so that the tests
// need no copy of either.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"os"

	"smith/internal/opencode"
)

func main() {
	url := flag.String("model-url", "", "the model endpoint, ending in /v1")
	model := flag.String("model", "test-model", "the model's name")
	flag.Parse()
	settings, err := opencode.Settings{BaseURL: *url, APIKey: "none", Model: *model}.JSON()
	if err != nil {
		log.Fatal(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
		"settings": json.RawMessage(settings),
		"env":      opencode.Env(),
	}); err != nil {
		log.Fatal(err)
	}
}
