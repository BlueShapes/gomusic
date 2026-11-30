package audio

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// yt-dlp can start its own FFmpeg or JavaScript process. Cancel the group on
// Linux so stopping an audio source also stops those children.
func isolateDownloader(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
