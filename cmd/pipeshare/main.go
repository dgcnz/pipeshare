package main

import (
	"os"

	"pipeshare/internal/cli"
)

func main() { os.Exit(cli.Run(os.Args[1:])) }
