//go:build windows

package main

import (
	"context"
	"io"
	"unsafe"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	winopts "github.com/wailsapp/wails/v2/pkg/options/windows"
	"github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.org/x/sys/windows"

	"github.com/jeremypoulter/google-sync/internal/browser"
	"github.com/jeremypoulter/google-sync/internal/gui"
)

// wailsEmitter sends events to the page.
type wailsEmitter struct{ ctx context.Context }

func (e *wailsEmitter) Emit(event string, data any) {
	if e.ctx != nil {
		runtime.EventsEmit(e.ctx, event, data)
	}
}

func cmdGUI(_ context.Context, args []string, _ io.Writer) error {
	var c common
	fs := newFlags("gui", &c)
	if _, err := parseInterspersed(fs, args); err != nil {
		return err
	}
	sess, err := c.session()
	if err != nil {
		return err
	}
	em := &wailsEmitter{}
	a := gui.New(sess, em, browser.Open)
	return wails.Run(&options.App{
		Title:     "GMigrate",
		Width:     960,
		Height:    720,
		MinWidth:  640,
		MinHeight: 520,
		AssetServer: &assetserver.Options{
			Assets: gui.Assets(),
		},
		OnStartup: func(ctx context.Context) {
			em.ctx = ctx
			a.Startup(ctx)
		},
		OnShutdown: a.Shutdown,
		Bind:       []any{a},
		Windows: &winopts.Options{
			// Follow the system's light or dark setting.
			Theme: winopts.SystemDefault,
		},
	})
}

var (
	kernel32                  = windows.NewLazySystemDLL("kernel32.dll")
	procGetConsoleProcessList = kernel32.NewProc("GetConsoleProcessList")
	procFreeConsole           = kernel32.NewProc("FreeConsole")
)

// startedFromExplorer reports whether the exe was double-clicked, rather
// than run from a terminal: then this process is the only one attached to
// its console window.
func startedFromExplorer() bool {
	var pids [2]uint32
	n, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return n == 1
}

// hideConsole closes the console window a double-click opened, so only the
// GUI shows.
func hideConsole() { _, _, _ = procFreeConsole.Call() }

// showStartupError shows an error in a message box, for when the window
// could not open after a double-click and there is no console to print to.
func showStartupError(msg string) {
	title, _ := windows.UTF16PtrFromString("GMigrate could not start")
	text, err := windows.UTF16PtrFromString(msg)
	if err != nil {
		return
	}
	_, _ = windows.MessageBox(0, text, title, windows.MB_OK|windows.MB_ICONERROR)
}
