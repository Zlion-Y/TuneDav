//go:build !linux

package main

import "errors"

func restartUpdatedProgram(string) error { return errors.New("自动重启仅支持 Linux") }
