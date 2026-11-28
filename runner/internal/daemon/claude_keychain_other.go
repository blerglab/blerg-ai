//go:build !unix

package daemon

import "os/exec"

func configureKeychainProcess(cmd *exec.Cmd) {}
