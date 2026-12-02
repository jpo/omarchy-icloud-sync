package main

import (
	"os"

	"github.com/jpo/icloud-sync/internal/cli"
)

func main() {
	os.Exit(cli.Execute())
}
