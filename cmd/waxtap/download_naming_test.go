package main

import (
	"context"
	"testing"
)

// A listing leaves an entry's author empty where YouTube does not name it, a
// one-channel playlist under another --hl for one. A template that prints the
// author then looks the video up, as one that prints the itag does, and any
// other template still costs no request.
func TestNamingDataLooksUpAMissingAuthor(t *testing.T) {
	for _, tc := range []struct {
		name, template, author string
		playerFails            bool
		want                   string
	}{
		{"missing and printed", "{author} - {id}.{ext}", "", false, "T - dummyVideo0.mp3"},
		{"missing and not printed", "{title}.{ext}", "", true, "Listed.mp3"},
		{"listed", "{author} - {id}.{ext}", "Listed Author", true, "Listed Author - dummyVideo0.mp3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := previewEnv(t, 0, 1, tc.playerFails)
			df := &downloadFlags{template: tc.template, format: "mp3"}
			td, err := env.namingData(context.Background(), "dummyVideo0", df, "Listed", tc.author, 1)
			if err != nil {
				t.Fatal(err)
			}
			if got := expandTemplate(tc.template, td); got != tc.want {
				t.Errorf("name = %q, want %q", got, tc.want)
			}
		})
	}
}
