//go:build !linux

package audio

import "os/exec"

func isolateDownloader(*exec.Cmd) {}
