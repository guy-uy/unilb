//go:build !windows && !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package main

import (
	"errors"
	"os"
)

// hideInput isn't available here: the password is read like piped input.
func hideInput(*os.File) (func(), error) { return nil, errors.New("not supported") }
