//go:build !linux

package main

import "errors"

// newFindWatch is the folder watch of the file name index, which only Linux has: elsewhere the
// index is checked on a timer.
func newFindWatch() (findWatch, error) {
	return nil, errors.New("folder watches need Linux")
}
