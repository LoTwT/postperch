//go:build !unix

package application

import "os"

func tryFlockExclusive(*os.File) (bool, error) {
	return true, nil
}

func unlockFlock(*os.File) error {
	return nil
}
