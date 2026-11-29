package engine

import "errors"

// Files gives tools access to the user's files: the body of an upload
// (body_file), the place a downloaded file is saved (save_to) and a private
// place for secrets an API shows only once. The CLI uses the local disk; a
// remote server passes nil, which removes body_file and save_to from the
// tools and keeps secrets out of the answer (the user sees them in the
// panel).
type Files interface {
	// Read returns the regular file at path (relative paths resolve against
	// the project directory) and the path it resolved to.
	Read(path string) (data []byte, resolved string, err error)
	// Save writes data to a new file at path, readable only by the user. It
	// fails with an error wrapping ErrExists when the file exists.
	Save(path string, data []byte) (resolved string, err error)
	// SaveSecret keeps an answer holding secrets for the user and returns
	// where (a file only they can read).
	SaveSecret(tool string, data []byte) (string, error)
}

// ErrExists is returned by Files.Save when the file exists already.
var ErrExists = errors.New("file exists")
