//go:build !windows

package gateway

import "os"

func readProfileFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}
