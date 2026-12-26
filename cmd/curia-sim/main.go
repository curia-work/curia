package main

import (
	"os"

	"github.com/curia-work/curia/internal/simagent"
)

func main() {
	os.Exit(simagent.RunCLI(os.Args))
}
