package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
)

func runPrivateStorageCheck(args []string, lookup func(string) (string, bool), output, diagnostic io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(diagnostic, "Usage: media check-private-storage <tenant-uuid>")
		return 2
	}
	tenant, err := uuid.Parse(args[0])
	if err != nil || tenant == uuid.Nil {
		fmt.Fprintln(diagnostic, "A tenant UUID is required for the scoped storage probe.")
		return 2
	}
	runtime, err := loadRuntimeConfig(lookup)
	if err != nil {
		fmt.Fprintln(diagnostic, "Media runtime settings are missing or invalid.")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	store, err := configureObjectStore(ctx, runtime)
	if err != nil {
		fmt.Fprintln(diagnostic, "Media storage configuration is unavailable.")
		return 2
	}
	facts, err := store.CheckPrivateStorage(ctx, tenant)
	if json.NewEncoder(output).Encode(facts) != nil || err != nil {
		return 1
	}
	return 0
}
