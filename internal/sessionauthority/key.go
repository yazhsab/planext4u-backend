package sessionauthority

import (
	"io"
	"os"
)

// ReadKey accepts exactly32-64 raw secret bytes. Whitespace is significant.
func ReadKey(path string) ([]byte, error) {
	info, e := os.Lstat(path)
	if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() < 32 || info.Size() > 64 {
		return nil, ErrInvalid
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, ErrInvalid
	}
	defer f.Close()
	current, e := f.Stat()
	if e != nil || !os.SameFile(info, current) || !current.Mode().IsRegular() || current.Mode().Perm()&0077 != 0 || current.Size() < 32 || current.Size() > 64 {
		return nil, ErrInvalid
	}
	b, e := io.ReadAll(io.LimitReader(f, 65))
	if e != nil || !keyValid(b) {
		return nil, ErrInvalid
	}
	return b, nil
}
