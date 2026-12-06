package main

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommittedCases(t *testing.T) {
	root := filepath.Join("..", "..", "eval", "cases")
	count := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || filepath.Ext(path) != ".json" {
			return nil
		}
		count++
		t.Run(path, func(t *testing.T) {
			c, err := loadCase(path)
			if err != nil {
				t.Fatal(err)
			}
			required := func(field, value string) {
				if strings.TrimSpace(value) == "" {
					t.Errorf("%s: %s must not be blank", path, field)
				}
			}
			required("name", c.Name)
			required("repo", c.Repo)
			required("base", c.Base)
			required("head", c.Head)
			for _, list := range []struct {
				field string
				items []Expected
			}{{"expected", c.Expected}, {"known_false", c.KnownFalse}} {
				seen := make(map[string]bool)
				for i, annotation := range list.items {
					field := fmt.Sprintf("%s[%d]", list.field, i)
					required(field+".id", annotation.ID)
					required(field+".path", annotation.Path)
					if seen[annotation.ID] {
						t.Errorf("%s: %s.id %q is duplicated", path, field, annotation.ID)
					}
					seen[annotation.ID] = true
					if annotation.StartLine < 1 {
						t.Errorf("%s: %s.start_line must be positive, got %d", path, field, annotation.StartLine)
					}
					if annotation.EndLine < 1 || annotation.EndLine < annotation.StartLine {
						t.Errorf("%s: %s.end_line must be positive and at least start_line, got %d", path, field, annotation.EndLine)
					}
				}
			}
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if count == 0 {
		t.Fatalf("%s: no case JSON files found", root)
	}
}
