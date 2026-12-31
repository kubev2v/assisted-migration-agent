// migration-registry checks newly added migration versions against a base ref.
//
// Usage: (from the repository root, after fetching the base branch)
//
//	go run ./tools/migration-registry -base origin/main
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/kubev2v/assisted-migration-agent/internal/store/migrations"
)

func main() {
	base := flag.String("base", "", "ref holding the base branch, for example origin/main")
	flag.Parse()

	if *base == "" {
		fmt.Fprintln(os.Stderr, "migration-registry: -base is required")
		os.Exit(2)
	}

	failed := false
	for _, kind := range []migrations.SchemaKind{migrations.MainSchema, migrations.CollectionSchema} {
		if err := checkKind(*base, kind); err != nil {
			fmt.Fprintf(os.Stderr, "migration-registry: %v\n", err)
			failed = true
		}
	}

	if failed {
		os.Exit(1)
	}
}

func checkKind(base string, kind migrations.SchemaKind) error {
	dir := filepath.Join("internal", "store", "migrations", string(kind))
	upDir := filepath.Join(dir, "up")

	added, err := addedMigrations(base, upDir)
	if err != nil {
		return err
	}

	baseFiles, err := migrationsOnBase(base, upDir)
	if err != nil {
		return err
	}

	return migrations.CheckAgainstBase(kind, added, baseFiles)
}

func addedMigrations(base, dir string) ([]string, error) {
	output, err := git("diff", "--name-only", "--diff-filter=A", "--no-renames", base, "HEAD", "--", dir)
	if err != nil {
		return nil, fmt.Errorf("listing new migrations under %s: %w", dir, err)
	}
	return basenames(output), nil
}

func migrationsOnBase(base, dir string) ([]string, error) {
	output, err := git("ls-tree", "--name-only", "-r", base, "--", dir)
	if err != nil {
		return nil, fmt.Errorf("listing migrations on %s under %s: %w", base, dir, err)
	}
	return basenames(output), nil
}

func basenames(output string) []string {
	paths := strings.Fields(output)
	names := make([]string, 0, len(paths))
	for _, path := range paths {
		names = append(names, filepath.Base(path))
	}
	return names
}

func git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	output, err := cmd.Output()
	if err != nil {
		if message := strings.TrimSpace(stderr.String()); message != "" {
			err = fmt.Errorf("%w: %s", err, message)
		}
		return "", err
	}
	return string(output), nil
}
