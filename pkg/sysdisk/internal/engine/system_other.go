//go:build !linux

package engine

func System() *Checker                                  { return &Checker{} }
func validFD(int) bool                                  { return false }
func resolve(string, func(int) uint64) (uint64, Reason) { return 0, "path_io" }
