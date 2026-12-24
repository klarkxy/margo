package tray

import (
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func t04Status() api.Status {
	return api.Status{Language: "zh", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"}
}

func t04PRFor(d store.Draft) engine.PRView {
	pr := testPRView(d.Owner+"/"+d.Repo, d.Number)
	pr.Title = d.Title
	pr.Author = "klarkxy"
	pr.Head = d.HeadSHA
	if d.HTMLURL != "" {
		pr.HTMLURL = d.HTMLURL
	}
	return pr
}
