package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/guy-uy/unilb/internal/access"
)

// hashPassword is unilb -hash-password: it asks for a password (twice,
// without showing it) and prints the hash to put in the config file.
// Piped input works too:  echo "my password" | unilb -hash-password
func hashPassword() error {
	in := bufio.NewReader(os.Stdin)
	restore, err := hideInput(os.Stdin)
	interactive := err == nil
	var password string
	if interactive {
		// Ctrl+C while typing must give the terminal its echo back.
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt)
		go func() {
			<-stop
			restore()
			fmt.Fprintln(os.Stderr)
			os.Exit(130)
		}()
		password, err = ask(in, "Password (hidden): ")
		if err == nil {
			var again string
			if again, err = ask(in, "Same again: "); err == nil && again != password {
				err = errors.New("the two passwords differ: nothing written")
			}
		}
		restore()
		signal.Stop(stop)
	} else {
		password, err = in.ReadString('\n')
		if err != nil && password != "" {
			err = nil // a last line without a newline is fine
		}
		password = strings.TrimRight(password, "\r\n")
	}
	if errors.Is(err, io.EOF) || (err == nil && password == "") {
		return errors.New(`no password given: run unilb -hash-password and type one, or pipe it in: echo "..." | unilb -hash-password`)
	}
	if err != nil {
		return err
	}
	h, err := access.HashPassword(password)
	if err != nil {
		return err
	}
	fmt.Println(h)
	if interactive {
		fmt.Fprintf(os.Stderr, "\nPut it in config.yaml, under a route or at the top level:\n\n  users:\n    yourname: %s\n\n", h)
	}
	return nil
}

func ask(in *bufio.Reader, prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	line, err := in.ReadString('\n')
	fmt.Fprintln(os.Stderr) // the Enter key wasn't shown either
	return strings.TrimRight(line, "\r\n"), err
}
