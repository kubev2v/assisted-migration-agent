package converters

import (
	"path"
	"strings"
)

// DiskFileName returns the basename of a datastore disk path.
func DiskFileName(file string) *string {
	if strings.HasPrefix(file, "[") {
		_, file, _ = strings.Cut(file, "] ")
	}
	if file == "" {
		return nil
	}

	name := path.Base(file)
	return &name
}
