package tray

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

type folderSelection struct {
	key, previous, path string
	adding              bool
	edit                uint64
	revision            string
	err                 error
}

func (m *Model) closeRepoPathEditor(key string) {
	if m.openRepoPath == key {
		m.openRepoPath = ""
	}
	delete(m.cfgActiveFields, "repo.path."+key)
	if m.editingRepoPaths[key] {
		delete(m.editingRepoPaths, key)
		m.reconcileConfigDirty()
	}
}

// The native modal is invoked off the render stack. Only the UI goroutine
// mutates the form, after matching the result to its original draft and target.
// Report interaction with Browse so field blur cannot unmount it mid-click.
func (m *Model) browseRepository(c *ui.Context, name, previous string, adding bool) bool {
	pick := m.PickRepoDirectory
	if pick == nil {
		return false
	}
	button := uiButtonSmall(c, m.Text("pickerBrowse"), btnSecondary).Disabled(m.folderResult != nil)
	if !button.Clicked() {
		return button.Pressed() || button.Focused()
	}
	result := folderSelection{key: store.RepoKey(name), previous: previous, adding: adding, edit: m.cfgEditRev, revision: m.cfgRevision}
	done := make(chan folderSelection, 1)
	m.folderResult = done
	redraw := m.Redraw
	go func() {
		result.path, result.err = pick(name)
		done <- result
		if redraw != nil {
			redraw()
		}
	}()
	return true
}

func (m *Model) consumeFolderSelection() {
	select {
	case result := <-m.folderResult:
		m.folderResult = nil
		if result.edit != m.cfgEditRev || result.revision != m.cfgRevision || m.repoTab != reposList {
			return
		}
		if result.err != nil {
			_ = m.record(fmt.Errorf("%s", m.Text("pickerFailed")))
			return
		}
		f := &m.cfgForm
		if result.adding {
			if result.path != "" && m.manualRepoOpen && store.RepoKey(pickerRepoName(f.NewRepoName)) == result.key && f.NewRepoPath == result.previous && f.newRepoNeedsPath(result.key) {
				f.NewRepoPath = result.path
				m.cfgEditRev++
			}
			return
		}
		repo := store.FindRepo(store.Config{Repos: f.Repos}, result.key)
		if repo != nil && repo.Path == result.previous && repo.EffectiveWatchMode() == store.RepoWatchInclude {
			if result.path == "" || result.path == repo.Path {
				if !f.repoNeedsPath(*repo) {
					m.closeRepoPathEditor(result.key)
				}
				return
			}
			repo.Path = result.path
			m.closeRepoPathEditor(result.key)
			m.stageConfigEdit()
		}
	default:
	}
}

func (m *Model) repoPathNotice(c *ui.Context, pal palette, name, path string) {
	if strings.TrimSpace(path) == "" {
		if m.cfgForm.repoNeedsPath(store.RepoConfig{Name: name, WatchMode: store.RepoWatchInclude}) {
			ui.Text(c, m.Text("cfgRepoPathNeeded")).FontSize(12).TextColor(pal.Danger)
		}
		return
	}
	// A clone can be renamed. The service exposes no remote-verification API,
	// so neither a basename match nor choosing a folder proves its identity.
	key := "pickerUnverified"
	_, repo, _ := strings.Cut(name, "/")
	parts := strings.FieldsFunc(strings.TrimSpace(path), func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) > 0 && !strings.EqualFold(parts[len(parts)-1], repo) {
		key = "pickerDifferent"
	}
	ui.Text(c, fmt.Sprintf(m.Text(key), name)).FontSize(12).TextColor(pal.Warning)
}
