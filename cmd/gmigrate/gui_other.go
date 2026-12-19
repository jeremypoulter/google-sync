//go:build !windows

package main

import (
	"context"
	"errors"
	"io"
)

func cmdGUI(context.Context, []string, io.Writer) error {
	return errors.New("the window is only built for Windows so far; use the commands (gmigrate help)")
}

func startedFromExplorer() bool { return false }

func hideConsole() {}

func showStartupError(string) {}
