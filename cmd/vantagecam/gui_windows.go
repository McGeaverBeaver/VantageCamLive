//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"fyne.io/systray"
	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"

	vantagecamlive "github.com/McGeaverBeaver/VantageCamLive"
	"github.com/McGeaverBeaver/VantageCamLive/internal/paths"
	"github.com/McGeaverBeaver/VantageCamLive/internal/winsvc"
)

const windowTitle = "VantageCam Live"

const helpURL = "https://github.com/McGeaverBeaver/VantageCamLive/blob/main/docs/windows.md"

var (
	user32            = windows.NewLazySystemDLL("user32.dll")
	procFindWindowW   = user32.NewProc("FindWindowW")
	procSetForeground = user32.NewProc("SetForegroundWindow")
	procShowWindow    = user32.NewProc("ShowWindow")
	procMessageBoxW   = user32.NewProc("MessageBoxW")
	procIsIconic      = user32.NewProc("IsIconic")
	errAlreadyRunning = fmt.Errorf("already running")
)

// singleInstance holds a named mutex for the life of the process.
func singleInstance(name string) (windows.Handle, error) {
	p, _ := windows.UTF16PtrFromString(name)
	h, err := windows.CreateMutex(nil, false, p)
	if err == windows.ERROR_ALREADY_EXISTS {
		if h != 0 {
			windows.CloseHandle(h)
		}
		return 0, errAlreadyRunning
	}
	return h, err
}

// focusExisting brings an open app window to the front.
func focusExisting() {
	title, _ := windows.UTF16PtrFromString(windowTitle)
	hwnd, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(title)))
	if hwnd == 0 {
		return
	}
	if r, _, _ := procIsIconic.Call(hwnd); r != 0 {
		procShowWindow.Call(hwnd, 9) // SW_RESTORE
	}
	procSetForeground.Call(hwnd)
}

func messageBox(text string) {
	t, _ := windows.UTF16PtrFromString(text)
	c, _ := windows.UTF16PtrFromString(windowTitle)
	procMessageBoxW.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), 0x40) // MB_ICONINFORMATION
}

// shellOpen opens a URL, folder or file with its default program.
func shellOpen(target string) {
	_ = windows.ShellExecute(0, ptr("open"), ptr(target), nil, nil, windows.SW_SHOWNORMAL)
}

// runSelf starts this program again with args; elevated asks for
// administrator rights (a UAC prompt).
func runSelf(elevated bool, args string) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	verb := "open"
	if elevated {
		verb = "runas"
	}
	_ = windows.ShellExecute(0, ptr(verb), ptr(exe), ptr(args), nil, windows.SW_HIDE)
}

func ptr(s string) *uint16 { p, _ := windows.UTF16PtrFromString(s); return p }

const trayMutex = `Local\VantageCamLiveTray`

// ensureTray starts the tray icon when it is not running, so opening
// VantageCam Live brings it back after "Close tray icon".
func ensureTray() {
	if h, err := windows.OpenMutex(windows.SYNCHRONIZE, false, ptr(trayMutex)); err == nil {
		windows.CloseHandle(h)
		return // already there
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	// The windowless build, so no console flashes up.
	if app := filepath.Join(filepath.Dir(exe), "vantagecam-app.exe"); fileExists(app) {
		exe = app
	}
	_ = windows.ShellExecute(0, ptr("open"), ptr(exe), ptr("tray"), nil, windows.SW_HIDE)
}

func fileExists(p string) bool { st, err := os.Stat(p); return err == nil && !st.IsDir() }

// runWindow opens the admin page (or the setup wizard with "setup") in a
// WebView2 window. A second launch brings the first window forward.
func runWindow(args []string, stderr io.Writer) int {
	page := "/"
	if len(args) > 0 && args[0] == "setup" {
		page = "/setup"
	}
	ensureTray()
	if _, err := singleInstance(`Local\VantageCamLiveWindow`); err == errAlreadyRunning {
		focusExisting()
		return 0
	}
	data := filepath.Join(os.Getenv("LOCALAPPDATA"), "VantageCamLive", "WebView2")
	_ = os.MkdirAll(data, 0o755)
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		DataPath:  data,
		AutoFocus: true,
		WindowOptions: webview2.WindowOptions{
			Title: windowTitle, Width: 1440, Height: 920, Center: true, IconId: 1,
		},
	})
	if w == nil {
		// No WebView2 runtime: the default browser still works.
		messageBox("The Microsoft Edge WebView2 Runtime is missing, so the admin page opens in your browser instead.\n\nInstall it from https://go.microsoft.com/fwlink/p/?LinkId=2124703 to get the app window.")
		shellOpen(localAdminURL(page))
		return 0
	}
	defer w.Destroy()
	ok := false
	for i := 0; i < 10 && !ok; i++ {
		if ok = adminUp(context.Background()); !ok {
			time.Sleep(time.Second)
		}
	}
	if ok {
		w.Navigate(localAdminURL(page))
	} else {
		w.SetHtml(notRunningPage)
	}
	w.Run()
	return 0
}

// runTray shows the tray icon: open the app, run the wizard, start or stop
// the service, open the data folder and the log.
func runTray(_ []string, stderr io.Writer) int {
	if _, err := singleInstance(trayMutex); err == errAlreadyRunning {
		return 0
	}
	systray.Run(trayReady, func() {})
	return 0
}

func trayReady() {
	systray.SetIcon(vantagecamlive.AppIcon)
	systray.SetTitle(windowTitle)
	systray.SetTooltip(windowTitle)
	open := systray.AddMenuItem("Open VantageCam Live", "Open the admin page")
	setup := systray.AddMenuItem("Setup wizard", "Camera, YouTube key, network and encoder")
	systray.AddSeparator()
	status := systray.AddMenuItem("Status: checking...", "")
	status.Disable()
	start := systray.AddMenuItem("Start service", "Start the broadcast service (asks for administrator rights)")
	stop := systray.AddMenuItem("Stop service", "Stop the broadcast service (asks for administrator rights)")
	systray.AddSeparator()
	folder := systray.AddMenuItem("Open data folder", paths.ConfigDir())
	logItem := systray.AddMenuItem("Open log", "vantagecam.log")
	help := systray.AddMenuItem("Help and guides", "Opens the Windows guide in your browser")
	systray.AddSeparator()
	quit := systray.AddMenuItem("Close tray icon", "The broadcast keeps running; opening VantageCam Live brings the icon back")
	systray.SetOnTapped(func() { runSelf(false, "window") })

	refresh := func() {
		st, err := winsvc.State()
		if err != nil {
			st = "unknown"
		}
		up := adminUp(context.Background())
		label := "Status: service " + st
		if st == "running" && !up {
			label += " (admin page not answering yet)"
		}
		status.SetTitle(label)
		systray.SetTooltip(windowTitle + " - " + st)
		if st == "running" || st == "starting" {
			start.Disable()
			stop.Enable()
		} else {
			start.Enable()
			stop.Disable()
		}
	}
	go func() {
		refresh()
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-open.ClickedCh:
				runSelf(false, "window")
			case <-setup.ClickedCh:
				runSelf(false, "window setup")
			case <-start.ClickedCh:
				runSelf(true, "service start")
				time.Sleep(3 * time.Second)
				refresh()
			case <-stop.ClickedCh:
				runSelf(true, "service stop")
				time.Sleep(3 * time.Second)
				refresh()
			case <-folder.ClickedCh:
				shellOpen(paths.ConfigDir())
			case <-logItem.ClickedCh:
				shellOpen(paths.Config("vantagecam.log"))
			case <-help.ClickedCh:
				shellOpen(helpURL)
			case <-quit.ClickedCh:
				systray.Quit()
				return
			case <-t.C:
				refresh()
			}
		}
	}()
}
