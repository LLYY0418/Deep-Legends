//go:build !windows

package main

func processWorkingSet() (uint64, bool) { return 0, false }
