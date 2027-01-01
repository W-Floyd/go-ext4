package ext4_test

import (
	"fmt"
	"log"
	"os"

	"github.com/W-Floyd/go-ext4"
)

func Example() {
	f, err := os.Open("assets/hierarchy_32.ext4")
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		log.Fatal(err)
	}

	fs, err := ext4.Open(f, info.Size())
	if err != nil {
		log.Fatal(err)
	}
	err = fs.Walk(func(f *ext4.File) error {
		if f.IsDir {
			return nil
		}
		extents, err := f.Extents()
		if err != nil {
			return err
		}
		fmt.Println(f.Path, f.Size, extents)
		return nil
	})
	if err != nil {
		log.Fatal(err)
	}

	// Output:
	// thejungle.txt 849597 [{55296 16384} {1016832 16384} {984064 32768} {918528 65536} {787456 131072} {579584 207872} {1033216 15360} {24576 14336} {21504 1024} {71680 348861}]
	// directory1/fortune2 56 [{420864 56}]
	// directory1/fortune1 48 [{421888 48}]
	// directory1/fortune5 344 [{427008 344}]
	// directory1/fortune6 111 [{428032 111}]
	// directory2/fortune9 39 [{432128 39}]
	// directory2/fortune10 303 [{433152 303}]
	// directory1/subdirectory1/fortune3 52 [{423936 52}]
	// directory1/subdirectory1/fortune4 65 [{424960 65}]
	// directory1/subdirectory2/fortune7 40 [{429056 40}]
	// directory1/subdirectory2/fortune8 20 [{430080 20}]
}
