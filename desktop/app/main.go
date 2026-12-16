//go:build production

// Package main hosts the Flows workspace in the system webview.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/romanvolkov/flows/desktop/update"
	"github.com/romanvolkov/flows/internal/builtin"
	"github.com/romanvolkov/flows/internal/client"
	"github.com/romanvolkov/flows/internal/command"
	"github.com/romanvolkov/flows/internal/config"
	"github.com/romanvolkov/flows/internal/host"
	"github.com/romanvolkov/flows/internal/localapi"
	"github.com/romanvolkov/flows/internal/paths"
	"github.com/romanvolkov/flows/internal/store"
	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/mac"
	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed all:frontend/dist
var assets embed.FS

type App struct {
	terminals           sync.Map
	nativeTerminals     sync.Map
	home                paths.Home
	ctx                 context.Context
	mu                  sync.Mutex
	file                string
	followMu            sync.Mutex
	unfollow            context.CancelFunc
	followID            uint64
	notificationMu      sync.Mutex
	notifications       map[string]struct{}
	notificationsSeeded bool
	cancelUpdates       context.CancelFunc
}

func (a *App) Version() string { return command.Version }

type workspaceState struct {
	Workspace store.Workspace           `json:"workspace"`
	Sessions  []localapi.SessionSummary `json:"sessions"`
}

type daemonConnection struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func (a *App) opened(path string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.file = filepath.Base(path)
}
func (a *App) OpenedFile() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	name := a.file
	a.file = ""
	return name
}
func (a *App) Request(action, payload string) (string, error) {
	method, path := http.MethodGet, ""
	switch action {
	case "choosePackageFolder", "chooseArchive", "exportArchive", "importArchive", "replaceArchive":
		return a.archiveRequest(action, payload)
	case "usage", "daily":
		var filter struct {
			From  string `json:"from"`
			TZ    string `json:"tz"`
			Query string `json:"query"`
		}
		if payload != "" {
			if err := json.Unmarshal([]byte(payload), &filter); err != nil {
				return "", err
			}
		}
		path = "/v1/usage"
		if action == "daily" {
			path += "/daily"
		}
		query := url.Values{"from": {filter.From}, "tz": {filter.TZ}}
		parsed, _ := url.ParseQuery(filter.Query)
		for key, values := range parsed {
			for _, value := range values {
				query.Add(key, value)
			}
		}
		path += "?" + query.Encode()
		payload = ""
	case "workspace", "settings", "harnesses", "sessions", "library", "workflows", "notifications", "schedules":
		path = "/v1/" + action
	case "stopSession":
		method, path = http.MethodPost, "/v1/sessions/"+url.PathEscape(payload)+"/stop"
		payload = ""
	case "stopNode":
		method, path = http.MethodPost, "/v1/nodes/"+url.PathEscape(payload)+"/stop"
		payload = ""
	case "removeNode":
		method, path = http.MethodPost, "/v1/nodes/"+url.PathEscape(payload)+"/remove"
		payload = ""
	case "resumeNode":
		method, path = http.MethodPost, "/v1/nodes/"+url.PathEscape(payload)+"/resume"
		payload = ""
	case "autoRenameNode":
		method, path = http.MethodPost, "/v1/nodes/"+url.PathEscape(payload)+"/auto-rename"
		payload = ""
	case "saveSettings":
		method, path = http.MethodPatch, "/v1/settings"
	case "environment":
		path = "/v1/environment"
	case "saveEnvironment":
		method, path = http.MethodPut, "/v1/environment"
	case "deleteEnvironment":
		method, path = http.MethodDelete, "/v1/environment/"+url.PathEscape(payload)
		payload = ""
	case "answerQuestion":
		var answer struct {
			ID     string `json:"id"`
			Answer string `json:"answer"`
		}
		if err := json.Unmarshal([]byte(payload), &answer); err != nil {
			return "", err
		}
		if answer.ID == "" {
			return "", errors.New("question ID is required")
		}
		method, path = http.MethodPost, "/v1/questions/"+url.PathEscape(answer.ID)+"/answer"
	case "runWorkflow":
		method, path = http.MethodPost, "/v1/workflows/run"
	case "retryWorkflow":
		method, path = http.MethodPost, "/v1/workflows/retry"
	case "putSchedule":
		method, path = http.MethodPost, "/v1/schedules/put"
	case "deleteSchedule":
		method, path = http.MethodDelete, "/v1/schedules/"+url.PathEscape(payload)
		payload = ""
	case "newSession":
		method, path = http.MethodPost, "/v1/runs"
	case "previewPackage":
		method, path = http.MethodPost, "/v1/library/preview"
	case "validatePackage":
		method, path = http.MethodPost, "/v1/library/validate"
	case "previewArchive":
		method, path = http.MethodPost, "/v1/library/preview-archive"
		data, _ := json.Marshal(map[string]string{"path": payload})
		payload = string(data)
	case "repairImport":
		method, path = http.MethodPost, "/v1/library/repair"
	case "importPackage":
		method, path = http.MethodPost, "/v1/library/import"
	case "preview":
		if payload == "" || filepath.Base(payload) != payload || payload == "." || payload == ".." {
			return "", errors.New("invalid attempt")
		}
		path = "/v1/preview/" + payload
		payload = ""
	default:
		return "", errors.New("unknown workspace action")
	}
	timeout := 12 * time.Second
	if action == "validatePackage" || action == "previewArchive" {
		timeout = 40 * time.Second
	}
	if action == "autoRenameNode" {
		timeout = 55 * time.Second
	} else if action == "newSession" || action == "repairImport" {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, err := client.Connect(ctx, a.home, client.StartInstalled)
	if err != nil {
		return "", err
	}
	defer c.Close()
	var out json.RawMessage
	err = c.JSON(ctx, method, path, payload, &out)
	if err == nil && action == "saveSettings" {
		applyNativeTerminalConfig(a.nativeTerminalConfig())
		if settings, loadErr := config.LoadSettings(a.home.Settings()); loadErr == nil && settings.Notifications.Enabled && settings.Notifications.DesktopAlerts {
			requestDesktopNotificationPermission()
		}
	}
	return string(out), err
}
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	settings, err := config.LoadSettings(a.home.Settings())
	if err == nil && settings.Notifications.Enabled && settings.Notifications.DesktopAlerts {
		requestDesktopNotificationPermission()
	}
	updateCtx, cancelUpdates := context.WithCancel(ctx)
	a.cancelUpdates = cancelUpdates
	checker := update.NewChecker(update.Config{
		CurrentVersion: command.Version,
		StatePath:      filepath.Join(a.home.Cache, "update-check.json"),
		MiddayMinute:   -1,
		OnUpdate: func(rel update.Release) bool {
			settings, err := config.LoadSettings(a.home.Settings())
			if err != nil || !settings.Notifications.Enabled || !settings.Notifications.DesktopAlerts {
				return false
			}
			title := "Flows " + rel.Tag + " available"
			body := fmt.Sprintf("You are on v%s. Click to view the release on GitHub.", strings.TrimPrefix(command.Version, "v"))
			showDesktopNotification(title, body, rel.URL, settings.Notifications.Sound)
			return true
		},
	})
	go checker.Run(updateCtx)
}

func (a *App) shutdown(context.Context) {
	if a.cancelUpdates != nil {
		a.cancelUpdates()
	}
	a.nativeTerminals.Range(func(key, _ any) bool {
		if id, ok := key.(string); ok {
			a.Detach(id)
		}
		return true
	})
	a.terminals.Range(func(key, _ any) bool {
		if id, ok := key.(string); ok {
			a.Detach(id)
		}
		return true
	})
}

// OpenLibrary opens the selected user package folder in Finder.
func (a *App) OpenLibrary(kind string) error {
	var path string
	switch kind {
	case "workflows":
		path = a.home.Workflows()
	case "tools":
		path = a.home.Tools()
	default:
		return errors.New("unknown library folder")
	}
	return exec.Command("open", path).Run()
}

// Follow starts a snapshot and event stream after the web view has subscribed.
func (a *App) Follow() {
	a.followMu.Lock()
	if a.unfollow != nil {
		a.unfollow()
	}
	ctx, cancel := context.WithCancel(a.ctx)
	a.unfollow = cancel
	a.followID++
	id := a.followID
	a.followMu.Unlock()

	go func() {
		defer func() {
			a.followMu.Lock()
			if a.followID == id {
				a.unfollow = nil
			}
			a.followMu.Unlock()
		}()
		for ctx.Err() == nil {
			c, err := client.Connect(ctx, a.home, client.StartInstalled)
			if err != nil {
				a.connection(false, err)
				if !waitForRetry(ctx) {
					return
				}
				continue
			}
			err = a.followConnection(ctx, c)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				a.connection(false, err)
			}
			if !waitForRetry(ctx) {
				return
			}
		}
	}()
}

func (a *App) followConnection(ctx context.Context, c *client.Client) error {
	defer c.Close()
	connCtx, cancelConn := context.WithCancel(ctx)
	coalescer := newSnapshotCoalescer(connCtx, defaultSnapshotCoalesceWindow, func(flushCtx context.Context) {
		view, err := c.Workspace(flushCtx)
		if err != nil {
			if flushCtx.Err() == nil {
				a.connection(false, err)
			}
			return
		}
		a.publishWorkspace(flushCtx, c, view)
	})
	defer coalescer.Close()
	defer cancelConn()

	// Refresh the daemon's workflow/tool library on app startup and reconnect
	// so on-disk removals or edits made while Flows was closed are reflected immediately.
	refreshCtx, cancelRefresh := context.WithTimeout(connCtx, 2*time.Second)
	var ignored json.RawMessage
	_ = c.JSON(refreshCtx, http.MethodGet, "/v1/library", "", &ignored)
	cancelRefresh()

	return c.Follow(connCtx, client.WorkspaceObserver{
		Reset: func(view store.Workspace, _ []string) {
			coalescer.FlushNow(func() {
				a.publishWorkspace(connCtx, c, view)
			})
		},
		Apply: func(store.Event) {
			coalescer.Trigger()
		},
		Connected: func(ok bool, err error) { a.connection(ok, err) },
	})
}

func waitForRetry(ctx context.Context) bool {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (a *App) publishWorkspace(ctx context.Context, c *client.Client, view store.Workspace) {
	var sessions []localapi.SessionSummary
	if err := c.JSON(ctx, http.MethodGet, "/v1/sessions", "", &sessions); err != nil {
		if ctx.Err() == nil {
			a.connection(false, err)
		}
		return
	}
	if ctx.Err() != nil {
		return
	}
	a.publishNotifications(ctx, c)
	wailsruntime.EventsEmit(a.ctx, "flows:snapshot", workspaceState{Workspace: view, Sessions: sessions})
	a.connection(true, nil)
}

func (a *App) publishNotifications(ctx context.Context, c *client.Client) {
	var notifications []builtin.Notification
	if err := c.JSON(ctx, http.MethodGet, "/v1/notifications", "", &notifications); err != nil {
		return
	}
	a.notificationMu.Lock()
	if a.notifications == nil {
		a.notifications = make(map[string]struct{})
	}
	if !a.notificationsSeeded {
		for _, notification := range notifications {
			a.notifications[notification.ID] = struct{}{}
		}
		a.notificationsSeeded = true
		a.notificationMu.Unlock()
		return
	}
	var added []builtin.Notification
	for _, notification := range notifications {
		if _, ok := a.notifications[notification.ID]; ok {
			continue
		}
		a.notifications[notification.ID] = struct{}{}
		added = append(added, notification)
	}
	a.notificationMu.Unlock()
	if len(added) == 0 {
		return
	}
	settings, err := config.LoadSettings(a.home.Settings())
	if err != nil || !settings.Notifications.Enabled || !settings.Notifications.DesktopAlerts {
		return
	}
	for _, notification := range added {
		showDesktopNotification(notification.Title, notification.Body, notification.DeepLink, settings.Notifications.Sound)
	}
}

func (a *App) connection(ok bool, err error) {
	state := daemonConnection{OK: ok}
	if err != nil {
		state.Error = err.Error()
	}
	wailsruntime.EventsEmit(a.ctx, "flows:connection", state)
}

func (a *App) Clipboard(text string) bool {
	return a.ctx != nil && wailsruntime.ClipboardSetText(a.ctx, text) == nil
}
func runNativeAttach(socketPath, sessionID string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return host.AttachNative(ctx, socketPath, sessionID, os.Stdin, os.Stdout, host.NativeAttachOptionsFromEnv())
}

func main() {
	if len(os.Args) >= 4 && os.Args[1] == "--native-attach" {
		if err := runNativeAttach(os.Args[2], os.Args[3]); err != nil && !errors.Is(err, context.Canceled) {
			log.Fatal(err)
		}
		return
	}
	home, err := paths.Resolve()
	if err != nil {
		log.Fatal(err)
	}
	app := &App{home: home}
	err = wails.Run(&options.App{Title: "Flows", Width: 1280, Height: 820, MinWidth: 700, MinHeight: 440,
		BackgroundColour: &options.RGBA{},
		AssetServer:      &assetserver.Options{Assets: assets}, Mac: &mac.Options{TitleBar: mac.TitleBarHidden(), WebviewIsTransparent: true, WindowIsTranslucent: true, Appearance: mac.NSAppearanceNameDarkAqua, OnFileOpen: app.opened}, OnStartup: app.startup, OnShutdown: app.shutdown,
		SingleInstanceLock: &options.SingleInstanceLock{UniqueId: "dev.flows.app", OnSecondInstanceLaunch: func(options.SecondInstanceData) { app.focusWindow() }},
		Bind:               []interface{}{app}})
	if err != nil {
		log.Fatal(err)
	}
}

func (a *App) focusWindow() {
	if a.ctx == nil {
		return
	}
	wailsruntime.WindowUnminimise(a.ctx)
	wailsruntime.WindowShow(a.ctx)
	wailsruntime.Show(a.ctx)
}
