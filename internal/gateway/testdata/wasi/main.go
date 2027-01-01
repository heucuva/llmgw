package main

import (
	"io"
	"os"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "inspect" {
		data, err := os.ReadFile("/source")
		if err != nil || len(os.Environ()) != 1 || os.Getenv("LABEL") != "fixed" {
			os.Exit(4)
		}

		if _, err := os.ReadFile("/private"); err == nil {
			os.Exit(5)
		}

		if err := os.WriteFile("/source", []byte("changed"), 0600); err == nil {
			os.Exit(6)
		}

		os.Stdout.Write(data)
		return
	}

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
