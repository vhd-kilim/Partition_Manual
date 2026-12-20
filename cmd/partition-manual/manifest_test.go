package main

import (
	"encoding/xml"
	"errors"
	"io"
	"os"
	"testing"
)

// The manifest ships next to PartitionManual.exe. If it is not well-formed XML
// (for example "--" inside a comment), Windows refuses to start the program
// with a side-by-side configuration error.
func TestAppManifestIsWellFormedXML(t *testing.T) {
	f, err := os.Open("app.manifest")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	dec := xml.NewDecoder(f)
	sawAssembly := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("app.manifest não é XML válido: %v", err)
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "assembly" {
			sawAssembly = true
		}
	}
	if !sawAssembly {
		t.Fatal("app.manifest não tem o elemento <assembly>")
	}
}
