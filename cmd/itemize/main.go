package main

import (
	"context"
	"os"

	"github.com/eshaffer321/itemize/internal/cli"
)

func main() {
	os.Exit(cli.Run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
