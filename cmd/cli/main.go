// Command cli is the program's command line.
package main

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"

	"smith/internal/cli"
)

func main() {
	e := cli.DefaultEnv()
	e.Password = func(prompt string) (string, error) {
		fmt.Fprint(os.Stdout, prompt)
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			// From a script: the next line of the input, never shown.
			line, err := e.In.ReadString('\n')
			fmt.Fprintln(os.Stdout)
			return strings.TrimRight(line, "\r\n"), err
		}
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stdout)
		return string(b), err
	}
	os.Exit(cli.Run(os.Args[1:], e))
}
