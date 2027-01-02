package documents

import (
	"errors"
	"os"
	"path/filepath"
)

type Scratch struct {
	cache *Cache
	entry document
}

func (file *Scratch) write(data []byte, flags int) error {
	cache := file.cache
	size := int64(len(data)) + int64(cache.aead.Overhead())
	if size > int64(cache.config.QuotaBytes)-(cache.used-file.entry.size) {
		return ErrQuota
	}

	path := filepath.Join(cache.dir, file.entry.id)
	out, err := os.OpenFile(path, os.O_WRONLY|flags, 0600)
	if err != nil {
		return err
	}

	sealed := cache.aead.Seal(nil, nil, data, []byte(file.entry.owner+":"+file.entry.id))
	_, err = out.Write(sealed)
	if err := errors.Join(err, out.Close()); err != nil {
		os.Remove(path)
		return err
	}

	cache.used += size - file.entry.size
	file.entry.size = size
	return nil
}

func (file *Scratch) Replace(data []byte) error {
	file.cache.mu.Lock()
	defer file.cache.mu.Unlock()
	if !file.cache.scratch[file] {
		return ErrMissing
	}

	return file.write(data, os.O_TRUNC)
}

func (file *Scratch) Read() ([]byte, error) {
	file.cache.mu.Lock()
	defer file.cache.mu.Unlock()
	if !file.cache.scratch[file] {
		return nil, ErrMissing
	}

	return file.cache.decrypt(&file.entry)
}

func (file *Scratch) Close() error {
	file.cache.mu.Lock()
	defer file.cache.mu.Unlock()
	return file.remove()
}

func (file *Scratch) remove() error {
	cache := file.cache
	if !cache.scratch[file] {
		return nil
	}

	if err := os.Remove(filepath.Join(cache.dir, file.entry.id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	cache.used -= file.entry.size
	delete(cache.scratch, file)
	file.entry.owner = ""
	return nil
}
