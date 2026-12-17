package web

import (
	"fmt"
	"os"
	"path/filepath"
)

// Profiles owns the Chromium profile folder of each workspace.
type Profiles interface {
	// Allocate creates the workspace's empty profile folder; allocating an existing one is not an
	// error.
	Allocate(workspaceID string) error
	// Remove deletes the folder with its cookies and sign-ins; removing a missing one is not an
	// error.
	Remove(workspaceID string) error
	// Dir is the folder Chromium runs on for the workspace.
	Dir(workspaceID string) (string, error)
}

// dirProfiles keeps one folder per workspace under root.
type dirProfiles struct{ root string }

// NewDirProfiles returns Profiles that store each workspace's folder at root/<workspace id>.
func NewDirProfiles(root string) Profiles { return dirProfiles{root: root} }

func (d dirProfiles) path(workspaceID string) (string, error) {
	if !idPattern.MatchString(workspaceID) {
		return "", fmt.Errorf("workspace id %q is not valid", workspaceID)
	}
	return filepath.Join(d.root, workspaceID), nil
}

func (d dirProfiles) Dir(workspaceID string) (string, error) { return d.path(workspaceID) }

func (d dirProfiles) Allocate(workspaceID string) error {
	p, err := d.path(workspaceID)
	if err != nil {
		return err
	}
	return os.MkdirAll(p, 0o700)
}

func (d dirProfiles) Remove(workspaceID string) error {
	p, err := d.path(workspaceID)
	if err != nil {
		return err
	}
	return os.RemoveAll(p)
}
