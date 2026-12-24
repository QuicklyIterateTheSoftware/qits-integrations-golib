package main

import (
	"fmt"
	"os"
)

const usage = "usage: openapigen generate | diff | check [-left-out <file>] | ids | words"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	switch {
	case len(args) == 1 && args[0] == "generate":
		return write(".")
	case len(args) == 1 && args[0] == "diff":
		return diff(".")
	case len(args) == 1 && args[0] == "check":
		return check(".", "")
	case len(args) == 1 && args[0] == "ids":
		return ids(".", technicalIDsFail, os.Stdout)
	case len(args) == 1 && args[0] == "words":
		return listWords(".", os.Stdout)
	case len(args) == 3 && args[0] == "check" && args[1] == "-left-out":
		return check(".", args[2])
	}
	return fmt.Errorf("%s", usage)
}
