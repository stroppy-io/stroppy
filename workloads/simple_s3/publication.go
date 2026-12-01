package simple_s3

import (
	"embed"
	"io/fs"

	"github.com/stroppy-io/stroppy/v6/internal/author"
)

//go:embed *.go README.md LICENSE
var published embed.FS

func publication(descriptor string) fs.FS { return author.Builtin(published, "simple_s3", descriptor) }
