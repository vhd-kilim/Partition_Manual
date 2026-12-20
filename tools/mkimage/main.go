// Command mkimage writes a small GPT disk image file with a fixed test layout.
//
// It is a development/CI helper only: it is not part of the Partition Manual
// program and is not shipped in releases. Usage:
//
//	go run ./tools/mkimage -scenario dualboot-win11-ubuntu -out disk.img
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
)

func main() {
	scenario := flag.String("scenario", "dualboot-win11-ubuntu", "layout: dualboot-win11-ubuntu, dual-windows-10-11, win-right-of-linux or fragmented-nvme-4kn")
	out := flag.String("out", "", "output image path (required)")
	flag.Parse()
	if *out == "" {
		fmt.Fprintln(os.Stderr, "uso: go run ./tools/mkimage -scenario <nome> -out <arquivo.img>")
		os.Exit(2)
	}
	disk, err := engine.CreateTestDiskImage(*out, *scenario)
	if err != nil {
		fmt.Fprintf(os.Stderr, "erro: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("%s: %d partições, %d bytes\n", *out, len(disk.Partitions), disk.SizeBytes)
}
