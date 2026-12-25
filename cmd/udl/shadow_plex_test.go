package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/jokull/udl/internal/plex"
)

// A movie library has no intro setting, and Plex refuses a whole request that
// names one. That left every reader on (2026-12-25).
func TestTurnOffAsksOnlyForSettingsTheLibraryHas(t *testing.T) {
	library := map[string]string{"enableCreditsMarkerGeneration": "true", "enableAdMarkerGeneration": "1", "enableBIFGeneration": "false", "unrelated": "1"}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			q := r.URL.Query()
			q.Del("X-Plex-Token")
			for k := range q {
				if _, ok := library[k]; !ok {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			for k := range q {
				library[k] = q.Get(k)
			}
			return
		}
		fmt.Fprint(w, "<MediaContainer>")
		for k, v := range library {
			fmt.Fprintf(w, `<Setting id="%s" value="%s"/>`, k, v)
		}
		fmt.Fprint(w, "</MediaContainer>")
	}))
	defer ts.Close()
	client, srv := plex.New("t"), plex.Server{URI: ts.URL, AccessToken: "x"}
	off := map[string]string{}
	for _, name := range libraryReaders {
		off[name] = "0"
	}
	run := func() (changed []string) {
		have, err := client.Preferences(context.Background(), srv, "1")
		if err != nil {
			t.Fatal(err)
		}
		if err := turnOff(have, off, &changed, func(p map[string]string) error {
			return client.SetSectionPreferences(context.Background(), srv, "1", p)
		}); err != nil {
			t.Fatal(err)
		}
		return changed
	}
	if got := run(); len(got) != 2 {
		t.Errorf("changed %v, want the credits and ad markers", got)
	}
	want := map[string]string{"enableCreditsMarkerGeneration": "0", "enableAdMarkerGeneration": "0", "enableBIFGeneration": "false", "unrelated": "1"}
	if !reflect.DeepEqual(library, want) {
		t.Errorf("library = %v", library)
	}
	if got := run(); got != nil {
		t.Errorf("a second run changed %v", got)
	}
}
