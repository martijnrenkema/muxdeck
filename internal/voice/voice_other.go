//go:build !linux

package voice

import (
	"os"
	"os/exec"
)

const supported = false

func startTied(cmd *exec.Cmd) error { return cmd.Start() }
func shrinkPipe(*os.File)           {}
