package carrierruntime

import (
	"io"
	"os"
	"strings"
	"syscall"
)

func ReadPrivateFile(path string, limit int64) ([]byte, error) {
	if strings.TrimSpace(path) != path {
		return nil, ErrUnavailable
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() < 1 || info.Size() > limit {
		return nil, ErrUnavailable
	}
	payload, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(payload) == 0 || int64(len(payload)) > limit {
		clear(payload)
		return nil, ErrUnavailable
	}
	return payload, nil
}
