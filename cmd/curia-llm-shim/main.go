package main

import (
	"os"

	"github.com/curia-work/curia/internal/llmshim"
)

func main() {
	os.Exit(llmshim.RunCLI(os.Args))
}
