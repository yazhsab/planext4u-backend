//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func serve(ctx context.Context, config config, keys secrets, output io.Writer) error {
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	authority, closeAuthority, err := openAuthority(startup, config, keys)
	cancel()
	if err != nil {
		return err
	}
	defer closeAuthority()
	handler, err := mediaerasurejournal.NewProtectionHandler(authority, keys.request)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	listener, cleanup, err := listenPrivate(config.socket, config.socketMode)
	if err != nil {
		return err
	}
	defer cleanup()
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       10 * time.Second,
		MaxHeaderBytes:    8192,
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	fmt.Fprintln(output, "checkpoint authority listening")

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			return err
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func listenPrivate(path string, mode os.FileMode) (*net.UnixListener, func(), error) {
	parentPath := filepath.Dir(path)
	parent, err := os.Lstat(parentPath)
	if err != nil || !parent.IsDir() {
		return nil, nil, mediaerasurejournal.ErrUnavailable
	}
	owner, ok := parent.Sys().(*syscall.Stat_t)
	perms := parent.Mode().Perm()
	if !ok || owner.Uid != uint32(os.Geteuid()) || (perms != 0o700 && perms != 0o710 && perms != 0o750) {
		return nil, nil, mediaerasurejournal.ErrInvalid
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return nil, nil, mediaerasurejournal.ErrConflict
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, nil, mediaerasurejournal.ErrUnavailable
	}
	// The standard unlink-on-close removes by path. Preserve a replacement
	// that the authorized parent owner may have installed independently.
	listener.SetUnlinkOnClose(false)
	original, err := os.Lstat(path)
	if err != nil || original.Mode()&os.ModeSocket == 0 {
		_ = listener.Close()
		return nil, nil, mediaerasurejournal.ErrUnavailable
	}
	cleanup := func() {
		_ = listener.Close()
		currentParent, parentErr := os.Lstat(parentPath)
		current, socketErr := os.Lstat(path)
		if parentErr == nil && socketErr == nil && os.SameFile(parent, currentParent) &&
			os.SameFile(original, current) && current.Mode()&os.ModeSocket != 0 {
			_ = os.Remove(path)
		}
	}
	if err := os.Chmod(path, mode); err != nil {
		cleanup()
		return nil, nil, mediaerasurejournal.ErrUnavailable
	}
	currentParent, parentErr := os.Lstat(parentPath)
	current, socketErr := os.Lstat(path)
	if parentErr != nil || socketErr != nil || !os.SameFile(parent, currentParent) ||
		!os.SameFile(original, current) || current.Mode().Perm() != mode {
		cleanup()
		return nil, nil, mediaerasurejournal.ErrUnavailable
	}
	return listener, cleanup, nil
}
