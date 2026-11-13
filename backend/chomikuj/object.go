package chomikuj

import (
	"strings"

	"github.com/wunderwungiel/rclone-chomikuj/backend/chomikuj/api"
)

// fileDisplayName returns the name a file is shown with: FileName plus
// "." plus FileType, unless FileName already ends with that suffix
// (compared case-insensitively) or there is no FileType.
func fileDisplayName(f *api.File) string {
	if f.FileType == "" {
		return f.FileName
	}
	suffix := "." + f.FileType
	if len(f.FileName) >= len(suffix) && strings.EqualFold(f.FileName[len(f.FileName)-len(suffix):], suffix) {
		return f.FileName
	}
	return f.FileName + suffix
}
