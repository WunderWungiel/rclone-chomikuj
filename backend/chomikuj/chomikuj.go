// Package chomikuj provides an interface to the Chomikuj.pl storage service
package chomikuj

import (
	"context"
	"errors"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/lib/encoder"
)

const (
	defaultUserAgent = "android/3.8.4 (rclone; go)"
	defaultChunkSize = 512 * fs.Kibi
)

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "chomikuj",
		Description: "Chomikuj.pl",
		NewFs:       NewFs,
		Options: []fs.Option{{
			Name:     "username",
			Help:     "Chomikuj account name.",
			Required: true,
		}, {
			Name:       "password",
			Help:       "Chomikuj account password.",
			Required:   true,
			IsPassword: true,
			Sensitive:  true,
		}, {
			Name:     "user_agent",
			Help:     "User-Agent sent to the Chomikuj mobile API.\n\nAny string of the form `android/x.y.z (...)` appears to be accepted.",
			Default:  defaultUserAgent,
			Advanced: true,
		}, {
			Name:     "chunk_size",
			Help:     "Upload chunk size.",
			Default:  defaultChunkSize,
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			Default: encoder.Base |
				encoder.EncodeWin |
				encoder.EncodeBackSlash |
				encoder.EncodeInvalidUtf8 |
				encoder.EncodeLeftSpace |
				encoder.EncodeRightSpace,
		}, {
			Name:     "root_folder_id",
			Help:     "ID of the folder to use as root.\n\nLeave blank (\"0\") to use the account root.",
			Default:  "0",
			Advanced: true,
		}},
	})
}

// Options defines the configuration for this backend
type Options struct {
	Username     string               `config:"username"`
	Password     string               `config:"password"`
	UserAgent    string               `config:"user_agent"`
	ChunkSize    fs.SizeSuffix        `config:"chunk_size"`
	Enc          encoder.MultiEncoder `config:"encoding"`
	RootFolderID string               `config:"root_folder_id"`
}

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	return nil, errors.New("not implemented")
}
