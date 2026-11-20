//go:build windows

package integration

import (
	"os/exec"
	"path/filepath"
)

// stopLeftoverProcesses works around envtest on Windows: Stop() sends SIGTERM, which
// Windows does not support, so etcd and kube-apiserver keep running after the tests. This
// stops only processes started from the envtest assets directory.
func stopLeftoverProcesses(assetsDir string) {
	dir, err := filepath.Abs(assetsDir)
	if err != nil {
		return
	}
	script := "Get-Process etcd, kube-apiserver -ErrorAction SilentlyContinue | " +
		"Where-Object { $_.Path -like '" + filepath.Join(dir, "*") + "' } | Stop-Process -Force"
	_ = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Run()
}
