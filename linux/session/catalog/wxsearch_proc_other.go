//go:build !windows

package catalog

import "os/exec"

func hideWXSearchWindow(*exec.Cmd) {}
