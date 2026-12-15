//go:build !unix

package store

import "os"

func acquireRunLock(lockPath string) (*os.File, error) {
	return nil, nil
}

func releaseRunLock(f *os.File) {}
