package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/egoist/mygo"
	"github.com/klarkxy/margo/internal/api"
	trayapp "github.com/klarkxy/margo/internal/tray"
)

type quitMode int

const (
	stopOwned quitMode = iota
	keepService
	stopService
)

func (mode quitMode) shouldStop(owned bool) bool {
	return mode == stopService || mode == stopOwned && owned
}

func (h *clientHolder) quitMenu(model *trayapp.App, request func(quitMode)) [2]*mygo.MenuItem {
	item := func(key string, mode quitMode) *mygo.MenuItem {
		return &mygo.MenuItem{Label: model.Text(key), Click: func(*mygo.MenuItem, *mygo.Window) { request(mode) }}
	}
	keep := item("tray.quitKeep", keepService)
	if h.lifecycle.TryLock() {
		defer h.lifecycle.Unlock()
		client, _ := h.get()
		if h.child.Owns(client) {
			return [2]*mygo.MenuItem{item("tray.quitStop", stopOwned), keep}
		}
		if client != nil {
			return [2]*mygo.MenuItem{keep, item("tray.quitStop", stopService)}
		}
	}
	return [2]*mygo.MenuItem{item("tray.quit", stopOwned), keep}
}

func (h *clientHolder) prepareQuit(ctx context.Context, mode quitMode, confirm func(api.Status, bool) bool) (ok bool, err error) {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.closing {
		return true, nil
	}
	h.closing = true
	defer func() { h.closing = ok }()
	if mode == keepService {
		return true, nil
	}
	client, _ := h.get()
	if h.child.Running() && !h.child.Owns(client) {
		if err := h.connectChild(ctx); err != nil && !errors.Is(err, api.ErrNotRunning) {
			return false, err
		}
		client, _ = h.get()
	}
	owned := h.child.Owns(client)
	if !mode.shouldStop(owned) {
		return true, nil
	}
	if client == nil {
		_, err := api.DiscoverContext(ctx)
		if errors.Is(err, api.ErrNotRunning) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return false, errors.New("service changed before shutdown")
	}
	status, err := client.Status(ctx)
	if err != nil {
		if _, probeErr := api.DiscoverContext(ctx); errors.Is(probeErr, api.ErrNotRunning) {
			return true, nil
		}
		return false, err
	}
	if (!owned || status.Running > 0 || status.Ready > 0 || status.AssistantRunning) && !confirm(status, owned) {
		return false, nil
	}
	if err := client.StopService(ctx, status); err != nil {
		return false, err
	}
	if owned {
		if err := h.child.Wait(ctx); err != nil {
			return false, err
		}
	}
	return true, nil
}

func installQuitHandler(app *mygo.Application, holder *clientHolder, model *trayapp.App, quitting *bool, stopPoll context.CancelFunc) func(quitMode) {
	pending := false
	ask := func(title, detail, action string) bool {
		result, err := mygo.Dialog.Message(mygo.MessageOptions{
			Type: mygo.MessageWarning, Title: "Margo", Message: title, Detail: detail,
			Buttons: []string{model.Text("common.cancel"), action}, CancelButton: 0, DefaultButton: 0,
		})
		return err == nil && result.Button == 1
	}
	confirm := func(status api.Status, owned bool) bool {
		detail := fmt.Sprintf(model.Text("tray.stopWork"), status.Running, status.Ready)
		if !owned {
			detail = model.Text("tray.shared") + "\n" + detail
		}
		if status.AssistantRunning {
			detail += "\n" + model.Text("tray.stopAssistant")
		}
		return ask(model.Text("tray.stopAsk"), detail, model.Text("tray.quitStop"))
	}
	request := func(mode quitMode) {
		if pending || *quitting {
			return
		}
		pending = true
		if model.HasUnsavedInput() && !ask(model.Text("tray.unsaved"), model.Text("tray.unsavedHint"), model.Text("tray.quit")) {
			pending = false
			return
		}
		model.SetExiting(true)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			ok, err := holder.prepareQuit(ctx, mode, confirm)
			mygo.RunOnMain(func() {
				pending = false
				if ok {
					*quitting = true
					app.Quit()
					return
				}
				model.SetExiting(false)
				if err != nil {
					log.Println("stop service:", err)
					mygo.Dialog.Error(model.Text("tray.stopFailed"), model.Text("tray.stopHint")+"\n"+err.Error())
				}
			})
		}()
	}
	app.OnBeforeQuit(func(event *mygo.QuitEvent) {
		if event.SessionEnding {
			*quitting = true
		}
		if *quitting {
			stopPoll()
			return
		}
		event.PreventDefault()
		request(stopOwned)
	})
	return request
}
