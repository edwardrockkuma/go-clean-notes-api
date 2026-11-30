// Command api runs the notes API.
package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/config"
)

func main() {
	if err := run(context.Background(), os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// run wires the application from its dependencies. For now it only loads and
// validates the configuration; ctx and stdout are used once the server starts.
func run(ctx context.Context, getenv func(string) string, stdout io.Writer) error {
	if _, err := config.Load(getenv); err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	return nil
}
