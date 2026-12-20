// Command photonregion keeps of a Photon dump (JSON lines, on stdin) the
// places of one US state (make photon): the header lines, then each place
// whose centroid lies in the state's box and whose address, if it names a
// state, names this one. The rest of the country never reaches the disk.
//
//	zstd -dc photon-dump-usa.jsonl.zst | photonregion -state TX -box -106.65,25.83,-93.50,36.51 > texas.jsonl
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
)

type place struct {
	Type    string `json:"type"`
	Content []struct {
		Address  map[string]any `json:"address"`
		Centroid []float64      `json:"centroid"`
	} `json:"content"`
}

func main() {
	state := flag.String("state", "TX", "the state's code, as the dump's address.state has it")
	box := flag.String("box", "-106.65,25.83,-93.50,36.51", "the state's box: west,south,east,north")
	flag.Parse()
	var b [4]float64
	parts := strings.Split(*box, ",")
	if len(parts) != 4 {
		log.Fatal("-box: west,south,east,north")
	}
	for i, p := range parts {
		var err error
		if b[i], err = strconv.ParseFloat(p, 64); err != nil {
			log.Fatal(err)
		}
	}
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	out := bufio.NewWriterSize(os.Stdout, 1<<20)
	defer out.Flush()
	marker := []byte(`"state":"`)
	read, kept := 0, 0
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 {
			read++
			if keep(line, marker, *state, b) {
				kept++
				if _, werr := out.Write(line); werr != nil {
					log.Fatal(werr)
				}
			}
		}
		if err != nil {
			break
		}
	}
	fmt.Fprintf(os.Stderr, "photonregion: %d of %d lines\n", kept, read)
}

func keep(line, marker []byte, state string, b [4]float64) bool {
	t := bytes.TrimSpace(line)
	if !bytes.HasPrefix(t, []byte(`{"type":"Place"`)) {
		return true // the header, the countries
	}
	// Most lines are another state's: a cheap look before decoding.
	if i := bytes.Index(t, marker); i >= 0 && !bytes.HasPrefix(t[i+len(marker):], []byte(state+`"`)) {
		return false
	}
	var p place
	if json.Unmarshal(t, &p) != nil || len(p.Content) == 0 {
		return false
	}
	c := p.Content[0]
	in := len(c.Centroid) == 2 && c.Centroid[0] >= b[0] && c.Centroid[0] <= b[2] && c.Centroid[1] >= b[1] && c.Centroid[1] <= b[3]
	if s, ok := c.Address["state"].(string); ok {
		return s == state && in // a few places of other states name it too
	}
	return in
}
