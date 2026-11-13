// Package chomikuj provides an interface to the Chomikuj.pl storage service
package chomikuj

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/rest"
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
		Overview: &overview.BackendConfig{
			Backend:          "chomikuj",
			Name:             "Chomikuj",
			Tier:             "Tier 4",
			Maintainers:      "Third party",
			FeaturesScore:    1,
			IntegrationTests: "Not run",
			DataIntegrity:    "Size only",
			Performance:      "Medium",
			Adoption:         "Experimental",
			Docs:             "Full",
			Security:         "Medium",
			Virtual:          false,
			Remote:           "TestChomikuj:",
			Features: []string{
				"About",
				"CanHaveEmptyDirectories",
				"DirMove",
				"Move",
				"Purge",
			},
			Hashes:    []string{},
			Precision: int64(fs.ModTimeNotSupported),
		},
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

// Fs represents a remote Chomikuj account
type Fs struct {
	name  string
	root  string
	opt   Options
	srv   *rest.Client
	pacer *fs.Pacer

	loginMu     sync.Mutex // serialises logins so concurrent 401s don't stampede
	mu          sync.RWMutex
	apiKey      string // protected by mu
	accountID   string // protected by mu
	accountName string // protected by mu
}

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	return nil, errors.New("not implemented")
}

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string { return f.name }

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string { return f.root }

// String converts this Fs to a string
func (f *Fs) String() string { return fmt.Sprintf("Chomikuj root '%s'", f.root) }
