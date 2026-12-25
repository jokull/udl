package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jokull/udl/internal/plex"
	"github.com/jokull/udl/internal/shadow"
)

// Plex reads whole files in the background to analyse them. On a shadow that
// downloads the friends' libraries: with these on, one shadow pulled 400 GB a
// night from friends' servers (2026-12-25).
var (
	// serverWideReaders have no per-library switch, so they go off everywhere.
	serverWideReaders = map[string]string{
		"GenerateBIFBehavior":         "never",
		"ButlerTaskDeepMediaAnalysis": "0",
	}
	// libraryReaders go off only in the libraries a shadow backs. Not every
	// library has every one, and Plex refuses the whole request over one it
	// does not know, so ask which exist first.
	libraryReaders = []string{
		"enableBIFGeneration",
		"enableIntroMarkerGeneration",
		"enableCreditsMarkerGeneration",
		"enableAdMarkerGeneration",
		"enableVoiceActivityGeneration",
		"enableLoudnessAnalysis",
	}
)

// tuneEvery repeats the check: a Plex update or a click can turn them back on.
const tuneEvery = 6 * time.Hour

// keepShadowPlexTuned runs beside the server and never delays it. Plex often
// starts later than the shadows, so a failure is retried soon.
func keepShadowPlexTuned(ctx context.Context, def *shadow.Def, a *shadowAgent) {
	retry := 5 * time.Second
	for {
		wait := tuneEvery
		changed, err := tuneShadowPlex(ctx, def)
		if err != nil {
			a.tuningErr.Store(err.Error())
			wait, retry = retry, min(2*retry, 10*time.Minute)
			fmt.Printf("%s plex may read whole files from this shadow: %v (retry in %s)\n", time.Now().UTC().Format(time.RFC3339), err, wait)
		} else {
			a.tuningErr.Store("")
			retry = 5 * time.Second
			if len(changed) > 0 {
				fmt.Printf("%s plex: turned off %v\n", time.Now().UTC().Format(time.RFC3339), changed)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// tuneShadowPlex turns off what reads whole files from def's mount and returns
// what it had to change.
func tuneShadowPlex(ctx context.Context, def *shadow.Def) (changed []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client := plex.New(plexToken())
	srv, err := client.DiscoverOwnedServer()
	if err != nil {
		return nil, err
	}
	real, _, err := resolveMount(def.Mount)
	if err != nil {
		return nil, err
	}
	sections, err := client.LibrarySections(*srv)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, s := range sections {
		for _, loc := range s.Locations {
			if locReal, _, lerr := resolveMount(loc); s.Type == def.Type && lerr == nil && locReal == real {
				keys = append(keys, s.Key)
			}
		}
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("no Plex library points at %s", real)
	}

	server, err := client.Preferences(ctx, *srv, "")
	if err != nil {
		return nil, err
	}
	errs := []error{turnOff(server, serverWideReaders, &changed, func(p map[string]string) error {
		return client.SetPreferences(ctx, *srv, p)
	})}
	off := make(map[string]string, len(libraryReaders))
	for _, name := range libraryReaders {
		off[name] = "0"
	}
	for _, key := range keys {
		library, err := client.Preferences(ctx, *srv, key)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, turnOff(library, off, &changed, func(p map[string]string) error {
			return client.SetSectionPreferences(ctx, *srv, key, p)
		}))
	}
	return changed, errors.Join(errs...)
}

// turnOff sets the preferences in want that exist in have and differ.
func turnOff(have, want map[string]string, changed *[]string, set func(map[string]string) error) error {
	put := map[string]string{}
	for name, v := range want {
		cur, exists := have[name]
		if !exists || cur == v || (v == "0" && cur == "false") {
			continue
		}
		put[name] = v
		*changed = append(*changed, name)
	}
	if len(put) == 0 {
		return nil
	}
	return set(put)
}
