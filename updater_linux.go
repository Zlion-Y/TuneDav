package main

import (
	"os"
	"syscall"
)

func restartUpdatedProgram(executable string) error {
	return syscall.Exec(executable, os.Args, os.Environ())
}
