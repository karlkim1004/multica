package main

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/multica-ai/multica/server/internal/util/secretbox"
)

func main() {
	if err := verify(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "chat secret verification failed")
		os.Exit(1)
	}
}

func verify(input io.Reader, output io.Writer) error {
	key, err := secretbox.LoadKey("MULTICA_CHAT_SECRET_KEY")
	if err != nil {
		return err
	}
	box, err := secretbox.New(key)
	if err != nil {
		return err
	}

	count := 0
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 4096), 8*1024*1024)
	for scanner.Scan() {
		ciphertextHex := strings.TrimSpace(scanner.Text())
		if ciphertextHex == "" {
			continue
		}
		ciphertext, err := hex.DecodeString(ciphertextHex)
		if err != nil {
			return err
		}
		plaintext, err := box.Open(ciphertext)
		if err != nil {
			return err
		}
		for i := range plaintext {
			plaintext[i] = 0
		}
		count++
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "decrypted=%d\n", count)
	return err
}
