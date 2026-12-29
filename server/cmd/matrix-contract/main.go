// Command matrix-contract compares two local Matrix stable OpenAPI snapshots.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/apidoc"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) != 3 || args[0] != "compare" {
		fmt.Fprintln(os.Stderr, "usage: matrix-contract compare BASE.json CANDIDATE.json")
		return 2
	}
	base, err := read(args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "base:", err)
		return 2
	}
	candidate, err := read(args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, "candidate:", err)
		return 2
	}
	changes := apidoc.Compare(base, candidate)
	report := struct {
		Base       string          `json:"base"`
		Candidate  string          `json:"candidate"`
		Compatible bool            `json:"compatible"`
		Changes    []apidoc.Change `json:"changes"`
	}{base.Info.Version, candidate.Info.Version, len(changes) == 0, changes}
	if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if len(changes) != 0 {
		return 1
	}
	return 0
}

func read(path string) (apidoc.Document, error) {
	f, err := os.Open(path)
	if err != nil {
		return apidoc.Document{}, err
	}
	defer f.Close()
	return apidoc.ReadSnapshot(f)
}
