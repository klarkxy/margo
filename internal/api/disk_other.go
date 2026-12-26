//go:build !linux && !darwin && !windows

package api

func diskSpace(string) (uint64, uint64) { return 0, 0 }
