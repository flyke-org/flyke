//go:build !linux && !darwin

package worker

func memoryBytes() int64 { return 0 }
