package ytimg

import "testing"

func TestParse(t *testing.T) {
	cases := map[string]Rung{
		"https://i.ytimg.com/vi/dummyVideo0/sddefault.jpg":                    {ID: "dummyVideo0", Name: "sddefault"},
		"https://i.ytimg.com/vi/dummyVideo0/hqdefault.jpg?sqp=-oaymwE&rs=AOn": {ID: "dummyVideo0", Name: "hqdefault"},
		"https://i.ytimg.com/vi_webp/dummyVideo0/maxresdefault.webp":          {ID: "dummyVideo0", Name: "maxresdefault"},
		"https://i.ytimg.com/vi/dummyVideo0/hq720_2.jpg?sqp=-oaymwE&rs=AOn":   {ID: "dummyVideo0", Name: "hq720_2"},
		"https://i9.ytimg.com/vi_webp/dummyVideo0/hqdefault.webp?a=1":         {ID: "dummyVideo0", Name: "hqdefault"},
		"https://i.ytimg.com/vi/dummyVideo0/hq720.jpg?v=6ae4fb55":             {ID: "dummyVideo0", Name: "hq720", Version: "6ae4fb55"},
		"https://example.com/vi/dummyVideo0/sddefault.jpg":                    {},
		"https://i.ytimg.com/an/dummyVideo0/sddefault.jpg":                    {},
		"https://i.ytimg.com/vi/short/sddefault.jpg":                          {},
		"https://notytimg.com/vi/dummyVideo0/sddefault.jpg":                   {},
		"https://i.ytimg.com/vi/dummyVideo0/":                                 {},
		"":                                                                    {},
	}
	for in, want := range cases {
		got, ok := Parse(in)
		if got != want || ok != (want != Rung{}) {
			t.Errorf("Parse(%q) = %+v, %v, want %+v", in, got, ok, want)
		}
	}
}

func TestRungURL(t *testing.T) {
	cases := map[Rung]string{
		{ID: "dummyVideo0", Name: "maxresdefault"}:              "https://i.ytimg.com/vi/dummyVideo0/maxresdefault.jpg",
		{ID: "dummyVideo0", Name: "hq720", Version: "6ae4fb55"}: "https://i.ytimg.com/vi/dummyVideo0/hq720.jpg?v=6ae4fb55",
	}
	for r, want := range cases {
		if got := r.URL(); got != want {
			t.Errorf("%+v.URL() = %q, want %q", r, got, want)
		}
	}
}

func TestRungAt(t *testing.T) {
	sd := Size{Name: "sddefault", Stem: "sd"}
	hq720 := Size{Name: "hq720", Stem: "hq720_"}
	cases := []struct {
		from string
		size Size
		want string
	}{
		{"mqdefault", sd, "sddefault"},
		{"hq720", sd, "sddefault"},
		{"", hq720, "hq720"},
		// A Short that lists frame 2 keeps it at every size.
		{"mq2", sd, "sd2"},
		{"sd2", hq720, "hq720_2"},
		{"hq720_2", sd, "sd2"},
		{"2", hq720, "hq720_2"},
		{"sddefault", MQDefault, "mqdefault"},
		{"hq720", MQDefault, "mqdefault"},
		{"hq2", MQDefault, "mq2"},
	}
	for _, tc := range cases {
		r := Rung{ID: "dummyVideo0", Name: tc.from, Version: "6ae4fb55"}
		got := r.At(tc.size)
		if got != (Rung{ID: "dummyVideo0", Name: tc.want, Version: "6ae4fb55"}) {
			t.Errorf("%q.At(%v) = %+v, want %q with the same video and version", tc.from, tc.size, got, tc.want)
		}
	}
}

// The two canvases i.ytimg.com keeps: a widescreen picture fills the 16:9 one
// and has bars on the 4:3 one.
func TestRungWide(t *testing.T) {
	cases := map[string]bool{
		"maxresdefault": true, "maxres2": true,
		"hq720": true, "hq720_2": true,
		"mqdefault": true, "mq2": true,
		"sddefault": false, "sd2": false,
		"hqdefault": false, "hq2": false,
		"default": false, "2": false,
	}
	for name, want := range cases {
		if got := (Rung{ID: "dummyVideo0", Name: name}).Wide(); got != want {
			t.Errorf("%q.Wide() = %v, want %v", name, got, want)
		}
	}
}

func TestIsVideoID(t *testing.T) {
	for _, ok := range []string{"dummyVideo0", "aBcD-_12345"} {
		if !IsVideoID(ok) {
			t.Errorf("IsVideoID(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "short", "twelvechars1", "has space01", "has+plus001"} {
		if IsVideoID(bad) {
			t.Errorf("IsVideoID(%q) = true, want false", bad)
		}
	}
}
