//go:build linux

package main

import "testing"

func TestFindFollowsTheDisk(t *testing.T) {
	watch, err := newFindWatch()
	if err != nil {
		t.Fatal(err)
	}
	followDisk(t, watch, func(string) {})
}
