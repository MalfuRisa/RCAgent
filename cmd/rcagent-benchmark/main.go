package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"

	"github.com/MalfuRisa/RCAgent-Go/internal/replay"
)

func main() {
	fixtures := flag.String("fixtures", "", "Read-only offline-data or cases directory")
	output := flag.String("output", "", "New directory for benchmark measurements")
	python := flag.String("python", "", "Python executable with the product dependencies")
	repository := flag.String("python-repo", "", "Read-only Python product repository")
	single := flag.String("case", "", "Run only this case for a targeted recheck")
	flag.Parse()
	if *fixtures == "" || *output == "" || *python == "" || *repository == "" {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := replay.Measure(ctx, *fixtures, *output, *python, *repository, *single, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
