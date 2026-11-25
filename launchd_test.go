// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestBundledLaunchdTemplatesHaveNoPersonalInputs(t *testing.T) {
	personalPlaylist := regexp.MustCompile(`list=PL[A-Za-z0-9_-]+`)
	for _, name := range []string{"com.marcelocantos.youtube-ingest.plist", "com.marcelocantos.youtube-analyze.plist"} {
		t.Run(name, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("scripts", "playlist-ingest", "launchd", name))
			if err != nil {
				t.Fatal(err)
			}
			decoder := xml.NewDecoder(strings.NewReader(string(body)))
			for {
				_, err := decoder.Token()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if strings.Contains(string(body), "/Users/marcelo/") || personalPlaylist.Match(body) {
				t.Error("bundled scheduler contains personal home or playlist inputs")
			}
		})
	}
}
