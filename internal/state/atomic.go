package state

import (
	"path/filepath"

	"github.com/klarkxy/margo/internal/store"
)

func writeFileAtomic(dir, name string, data []byte) error {
	return store.WriteFileAtomic(dir, "."+name+"-*.tmp", data, nil, func(tmpName string) error {
		return replaceFile(tmpName, filepath.Join(dir, name))
	})
}
