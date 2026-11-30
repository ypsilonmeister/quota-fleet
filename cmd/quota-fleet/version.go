package main

import (
	"fmt"
	"io"
)

// version is the release version of this binary. Release builds overwrite it with
// -ldflags "-X main.version=..." (see .goreleaser.yaml); other builds report "dev".
var version = "dev"

func printVersion(w io.Writer) {
	fmt.Fprintf(w, "quota-fleet %s\n", version)
}
