// Command treecle is a shared outliner for people and AI agents.
package main

import (
	"fmt"
	"os"

	"github.com/tibbes/treecle/internal/cli"
)

func main() {
	if err := cli.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "treecle:", err)
		os.Exit(1)
	}
}
