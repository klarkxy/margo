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
		return nil, errors.Join(fmt.Errorf("%w: %w", ErrIsolation, err), group.Close())
	}
	defer dirFD.Close()
	if err := group.configure(); err != nil {
		return nil, errors.Join(fmt.Errorf("%w: %w", ErrIsolation, err), group.Close())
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
		return nil, errors.Join(err, group.Close())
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
	return nil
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

func (g workerCgroup) Close() error {
	return os.Remove(string(g))
}
