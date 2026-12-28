package main

import (
	"os"

	"sdlc-flow/internal/flow"
)

func main() {
	os.Exit(flow.Run(os.Args[1:]))
}
