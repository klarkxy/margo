package diff

import "strings"

func NumberedFile(f *File, hunkIndexes []int) string {
	var b strings.Builder
	AppendNumberedFile(&b, f, hunkIndexes)
	return b.String()
}

func Numbered(files []*File) string {
	var b strings.Builder
	for i, f := range files {
		if i != 0 {
			b.WriteByte('\n')
		}
		AppendNumberedFile(&b, f, nil)
	}
	return b.String()
}
