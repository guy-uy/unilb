package main

import (
	"os"
	"syscall"
)

var setConsoleMode = syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleMode")

const enableEchoInput = 0x0004

// hideInput turns off echo in the console; it fails if f isn't a console.
func hideInput(f *os.File) (restore func(), err error) {
	h := syscall.Handle(f.Fd())
	var mode uint32
	if err := syscall.GetConsoleMode(h, &mode); err != nil {
		return nil, err
	}
	if r, _, err := setConsoleMode.Call(uintptr(h), uintptr(mode&^enableEchoInput)); r == 0 {
		return nil, err
	}
	return func() { _, _, _ = setConsoleMode.Call(uintptr(h), uintptr(mode)) }, nil
}
