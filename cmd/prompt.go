package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

var errPromptAborted = errors.New("prompt aborted")

func promptConfirm(r *bufio.Reader, message string, defaultVal bool) (bool, error) {
	hint := "[y/N]"
	if defaultVal {
		hint = "[Y/n]"
	}
	for {
		fmt.Printf("%s %s: ", message, hint)
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) == 0 {
				return defaultVal, errPromptAborted
			}
			if !errors.Is(err, io.EOF) {
				return defaultVal, err
			}
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		switch ans {
		case "":
			return defaultVal, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		default:
			fmt.Println("Please answer y or n.")
		}
	}
}

func promptInput(r *bufio.Reader, message string, validate func(string) error) (string, error) {
	for {
		fmt.Printf("%s", message)
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) == 0 {
				return "", errPromptAborted
			}
			if !errors.Is(err, io.EOF) {
				return "", err
			}
		}
		val := strings.TrimSpace(line)
		if validate != nil {
			if verr := validate(val); verr != nil {
				fmt.Printf("Invalid input: %v\n", verr)
				continue
			}
		}
		return val, nil
	}
}

func newPromptReader() *bufio.Reader {
	return bufio.NewReader(os.Stdin)
}
