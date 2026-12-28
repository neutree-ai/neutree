// Package content embeds the contents of the built-in datasets, about 15 MB.
// Import it from neutree-api only.
package content

import (
	"embed"
	"io/fs"
)

//go:embed *.jsonl.zst
var files embed.FS

// Open returns the zstd-compressed JSONL of a built-in dataset, or
// fs.ErrNotExist.
func Open(name string) (fs.File, error) {
	return files.Open(name + ".jsonl.zst")
}
