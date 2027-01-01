package workflow

import (
	"crypto/cipher"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/gateway"
)

type History struct {
	dir string
	box cipher.AEAD
}

type Summary struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Directory string    `json:"directory"`
	State     string    `json:"state"`
	Started   time.Time `json:"started"`
}

func NewHistory(profile string, keys *apikey.Store) (*History, error) {
	if keys == nil {
		return nil, nil
	}

	box, err := keys.WorkflowCipher()
	if err != nil {
		return nil, err
	}

	return &History{dir: profile + ".runs", box: box}, nil
}

func (history *History) acquire(id string) (func(), error) {
	if history == nil {
		return nil, errors.New("history requires an unlocked listener vault")
	}

	if !identifier.MatchString(id) || !filepath.IsLocal(id) {
		return nil, errors.New("invalid run ID")
	}

	if err := os.MkdirAll(history.dir, 0700); err != nil {
		return nil, err
	}

	path := filepath.Join(history.dir, id+".lock")
	lock := flock.New(path)
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}

	if !ok {
		return nil, errors.New("run is still active")
	}

	return func() { lock.Unlock() }, nil
}

func (history *History) RecordInference(result gateway.WorkflowResult) error {
	release, err := history.acquire(result.ID)
	if err != nil {
		return err
	}
	defer release()

	return history.save(&Run{Request: Request{Name: result.Name}, ID: result.ID, Started: result.Started,
		State: result.State, Persistent: true, Inference: &result})
}

func (history *History) save(run *Run) error {
	plain, err := json.Marshal(run)
	if err != nil {
		return err
	}

	sealed := history.box.Seal(nil, nil, plain, []byte(run.ID))
	clear(plain)
	temp, err := os.CreateTemp(history.dir, ".llmgw-*")
	if err != nil {
		return err
	}

	defer os.Remove(temp.Name())
	_, err = temp.Write(sealed)
	if err = errors.Join(err, temp.Sync(), temp.Close()); err != nil {
		return err
	}

	return os.Rename(temp.Name(), filepath.Join(history.dir, run.ID+".run"))
}

func (history *History) Read(id string) (*Run, error) {
	if history == nil {
		return nil, errors.New("history requires an unlocked listener vault")
	}

	if !identifier.MatchString(id) || !filepath.IsLocal(id) {
		return nil, errors.New("invalid run ID")
	}

	sealed, err := os.ReadFile(filepath.Join(history.dir, id+".run"))
	if err != nil {
		return nil, err
	}

	plain, err := history.box.Open(nil, nil, sealed, []byte(id))
	if err != nil {
		return nil, fmt.Errorf("cannot authenticate workflow run %s", id)
	}

	defer clear(plain)
	var run Run
	if err := codec.Decode(plain, &run); err != nil || run.ID != id {
		return nil, errors.New("invalid workflow record")
	}

	return &run, nil
}

func (history *History) Deny(id, digest string) (*Run, error) {
	release, err := history.acquire(id)
	if err != nil {
		return nil, err
	}

	defer release()
	run, err := history.Read(id)
	if err != nil {
		return nil, err
	}

	if err := run.checkApproval(digest); err != nil {
		return nil, err
	}

	run.State = denied
	if err := history.save(run); err != nil {
		return nil, err
	}

	return run, nil
}

func (history *History) List(directory string) ([]Summary, error) {
	if history == nil {
		return nil, errors.New("history requires an unlocked listener vault")
	}

	entries, err := os.ReadDir(history.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	result := []Summary{}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".run")
		if !ok || !entry.Type().IsRegular() {
			continue
		}

		run, err := history.Read(id)
		if err != nil {
			return nil, err
		}

		if directory == "" || run.Directory == directory {
			result = append(result, Summary{ID: id, Name: run.Name, Directory: run.Directory, Started: run.Started, State: run.State})
		}
	}

	slices.SortFunc(result, func(left, right Summary) int { return right.Started.Compare(left.Started) })
	return result, nil
}
