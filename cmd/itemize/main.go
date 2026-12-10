package main

import (
	"context"
	"os"

	"github.com/eshaffer321/itemize/internal/cli"
	"github.com/eshaffer321/itemize/internal/version"
)

func main() {
	version.Init()
	os.Exit(cli.Run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
