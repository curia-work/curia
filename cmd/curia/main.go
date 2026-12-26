package main

import (
	"os"

	"github.com/curia-work/curia/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args))
}
