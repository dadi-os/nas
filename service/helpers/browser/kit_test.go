package browser

import "github.com/dadi-os/nas/service/helpers"

func newTask(id, owner, purpose string) *helpers.Task {
	return &helpers.Task{ID: id, Kind: "browser", Owner: owner, Purpose: purpose, Memo: map[string]string{}}
}
