package ptcworker

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type workerCgroup string

func startLimited(cmd *exec.Cmd) (isolation, error) {
	parent := os.Getenv("MARGO_PTC_CGROUP")
	if parent == "" {
		return nil, fmt.Errorf("%w: MARGO_PTC_CGROUP must name a delegated cgroup v2 directory", ErrIsolation)
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(parent, &fs); err != nil {
		return nil, fmt.Errorf("%w: statfs %s: %w", ErrIsolation, parent, err)
	}
	if fs.Type != unix.CGROUP2_SUPER_MAGIC {
		return nil, fmt.Errorf("%w: %s is not on cgroup v2", ErrIsolation, parent)
	}
	dir, err := os.MkdirTemp(parent, "margo-ptc-")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrIsolation, err)
	}
	group := workerCgroup(dir)
	dirFD, err := os.Open(dir)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("%w: %w", ErrIsolation, err), os.Remove(dir))
	}
	defer dirFD.Close()
	if err := group.configure(); err != nil {
		return nil, errors.Join(fmt.Errorf("%w: %w", ErrIsolation, err), os.Remove(dir))
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = int(dirFD.Fd())
	if err := cmd.Start(); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			err = fmt.Errorf("%w: %w", ErrIsolation, err)
		}
		return nil, errors.Join(err, os.Remove(dir))
	}
	return group, nil
}

func (g workerCgroup) configure() error {
	for _, limit := range []struct{ name, value string }{
		{"memory.max", strconv.Itoa(memoryLimit)},
		{"memory.swap.max", "0"},
	} {
		path := filepath.Join(string(g), limit.name)
		if err := os.WriteFile(path, []byte(limit.value), 0); err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(data)) != limit.value {
			return fmt.Errorf("%s: got %q, want %s", path, data, limit.value)
		}
	}
	// Writing before clone can kill the incoming child. Check write access only.
	f, err := os.OpenFile(filepath.Join(string(g), "cgroup.kill"), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

func (g workerCgroup) Exhausted() bool {
	data, err := os.ReadFile(filepath.Join(string(g), "memory.events"))
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(line, " ")
		if key == "oom" || key == "oom_kill" {
			if count, _ := strconv.ParseUint(strings.TrimSpace(value), 10, 64); count > 0 {
				return true
			}
		}
	}
	return false
}

func (g workerCgroup) Kill() error {
	return os.WriteFile(filepath.Join(string(g), "cgroup.kill"), []byte("1"), 0)
}

func (g workerCgroup) Close() error {
	// Wait reaps the direct child only. SIGKILL delivery to descendants is asynchronous.
	killErr := g.Kill()
	deadline := time.Now().Add(time.Second)
	for {
		err := os.Remove(string(g))
		if !errors.Is(err, unix.EBUSY) || time.Now().After(deadline) {
			return errors.Join(killErr, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
