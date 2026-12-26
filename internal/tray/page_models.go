package tray

import "github.com/egoist/mygo/ui"

// modelsState is the state of the models section of the settings page:
// providers, model pools and per-model settings.
type modelsState struct{}

// modelsSection builds the models section inside the settings page.
func (a *App) modelsSection(c *ui.Context) {}

// modelPicker edits a model selection: "@pool" or "provider/model". An empty
// value inherits; inherited is shown as the placeholder.
func (a *App) modelPicker(c *ui.Context, key string, value *string, inherited string) {
	ui.TextInput(c.Key(key), value).Placeholder(inherited).Width(280)
}
