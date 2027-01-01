package jbd2

import (
	"fmt"
	"io"
)

func DumpBytes(data []byte) {
	fmt.Printf("DUMP: ")
	for _, x := range data {
		fmt.Printf("%02x ", x)
	}

	fmt.Printf("\n")
}

func ReadExactly(r io.Reader, buffer []byte) error {
	_, err := io.ReadFull(r, buffer)
	return err
}

// noEOF keeps a journal cut short from passing for one that has ended.
func noEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}
