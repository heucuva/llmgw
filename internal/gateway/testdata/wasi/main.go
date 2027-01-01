package main

import (
	"io"
	"os"
)

func main() {
	if len(os.Environ()) != 0 {
		os.Exit(2)
	}

	if _, err := os.Stat("/"); err == nil {
		os.Exit(3)
	}

	data, _ := io.ReadAll(os.Stdin)
	switch string(data) {
	case "wait":
		for {
		}
	case "fail":
		os.Stderr.WriteString("private diagnostic")
		os.Exit(1)
	case "invalid":
		os.Stdout.Write([]byte{0xff})
	default:
		os.Stdout.Write(data)
	}
}
