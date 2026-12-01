package dmdata

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// SocketRecord keeps the ID of the DMDATA socket the relay holds open, so the
// next process can close a socket its predecessor never closed: one that died
// with its host. Until then DMDATA counts that socket against the connection
// limit and refuses Socket Start with 409 until its ping timeout (about five
// minutes in practice). Socket IDs are not secret (the ticket is),
// and closing one needs only the socket.close permission the relay already has.
type SocketRecord interface {
	// Load returns the recorded ID, or "" when none is recorded.
	Load() (string, error)
	Save(id string) error
	Clear() error
}

// FileSocketRecord stores the ID in the named file. Save is durable when it
// returns, because the record matters most after the host dies.
type FileSocketRecord string

func (f FileSocketRecord) Load() (string, error) {
	b, err := os.ReadFile(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return "", errors.New("recorded DMDATA socket id is invalid")
	}
	return id, nil
}

func (f FileSocketRecord) Save(id string) error {
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return errors.New("invalid DMDATA socket id")
	}
	path := string(f)
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(id + "\n")
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	// Make the rename itself durable. Directories cannot be synced on every
	// platform, so a failure here is not an error.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func (f FileSocketRecord) Clear() error {
	if err := os.Remove(string(f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
