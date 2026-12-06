package main

import (
	"os"

	"github.com/jpo/omarchy-icloud-sync/internal/cli"
)

func main() {
	os.Exit(cli.Execute())
}
