//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package main

import "syscall"

const ioctlGet, ioctlSet = syscall.TIOCGETA, syscall.TIOCSETA
