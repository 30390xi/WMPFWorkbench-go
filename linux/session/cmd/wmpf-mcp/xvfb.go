package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errXvfbNotFound = errors.New("Xvfb is not installed")

// xDisplayLive reports whether an X server is accepting connections on sock.
func xDisplayLive(sock string) bool {
	conn, err := net.DialTimeout("unix", sock, 150*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// startXvfb launches a private Xvfb virtual display for headless Linux hosts.
// Stale lock and socket files left by an unclean shutdown are reclaimed so
// repeated restarts do not exhaust the display range. The returned stop
// function terminates the server and reaps the process.
func startXvfb() (string, func(), error) {
	path, err := exec.LookPath("Xvfb")
	if err != nil {
		return "", nil, errXvfbNotFound
	}
	for n := 90; n < 200; n++ {
		lock := fmt.Sprintf("/tmp/.X%d-lock", n)
		sock := fmt.Sprintf("/tmp/.X11-unix/X%d", n)
		if raw, err := os.ReadFile(lock); err == nil {
			pid, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if perr != nil || pid <= 0 {
				continue
			}
			if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err == nil {
				continue
			}
			if err := os.Remove(lock); err != nil {
				continue
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if _, err := os.Stat(sock); err == nil {
			if xDisplayLive(sock) {
				continue
			}
			if err := os.Remove(sock); err != nil {
				continue
			}
		}
		cmd := exec.Command(path, fmt.Sprintf(":%d", n), "-screen", "0", "1280x900x24", "-nolisten", "tcp")
		if err := cmd.Start(); err != nil {
			continue
		}
		exited := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(exited)
		}()
		ready := false
		for i := 0; i < 40; i++ {
			select {
			case <-exited:
				i = 40
				continue
			default:
			}
			if _, err := os.Stat(sock); err == nil {
				ready = true
				break
			}
			time.Sleep(75 * time.Millisecond)
		}
		if ready {
			select {
			case <-exited:
				ready = false
			default:
			}
		}
		if !ready {
			_ = cmd.Process.Kill()
			<-exited
			continue
		}
		var once sync.Once
		stop := func() {
			once.Do(func() {
				_ = cmd.Process.Kill()
				<-exited
			})
		}
		return fmt.Sprintf(":%d", n), stop, nil
	}
	return "", nil, errors.New("no free Xvfb display number found")
}
