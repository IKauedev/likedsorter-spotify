package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/dhowden/tag"
)

type Local struct {
	roots  []string
	albums []Album
	done   bool
}

func NewLocal(roots []string) (*Local, error) {
	for _, r := range roots {
		fi, err := os.Stat(r)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("a pasta %s não existe; em --dir informe a pasta onde estão suas músicas, ou tire o --dir para usar só as fontes online", r)
		}
		if err != nil {
			return nil, err
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("%s não é uma pasta", r)
		}
	}
	return &Local{roots: roots}, nil
}

func (l *Local) Name() string { return SourceLocal }

var localExts = map[string]bool{".mp3": true, ".flac": true, ".ogg": true, ".opus": true, ".m4a": true, ".aac": true, ".wav": true, ".aif": true, ".aiff": true, ".wma": true}

var numberedRe = regexp.MustCompile(`^(\d{1,3})(?:\s*[-._]\s*|\s+)(.+)$`)

func (l *Local) scan(ctx context.Context) error {
	if l.done {
		return nil
	}
	byKey := map[string]*Album{}
	var order []string
	for _, root := range l.roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				if p != root && errors.Is(err, fs.ErrPermission) {
					return nil
				}
				return err
			}
			if !d.Type().IsRegular() || !localExts[strings.ToLower(filepath.Ext(p))] {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return nil //nolint:nilerr
			}
			t, albumArtist, album, year := readLocal(root, p)
			t.Size = fi.Size()
			id := albumArtist + "/" + album
			k := Fold(albumArtist) + "/" + Fold(album)
			a := byKey[k]
			if a == nil {
				a = &Album{Source: SourceLocal, ID: id, Title: album, Artist: albumArtist, Year: year}
				byKey[k] = a
				order = append(order, k)
			}
			a.Tracks = append(a.Tracks, t)
			return nil
		})
		if err != nil {
			return fmt.Errorf("ler %s: %w", root, err)
		}
	}
	l.albums = nil
	for _, k := range order {
		a := byKey[k]
		sort.SliceStable(a.Tracks, func(i, j int) bool {
			x, y := a.Tracks[i], a.Tracks[j]
			if x.Disc != y.Disc {
				return x.Disc < y.Disc
			}
			return x.Number < y.Number
		})
		l.albums = append(l.albums, *a)
	}
	l.done = true
	return nil
}

func readLocal(root, p string) (t Track, albumArtist, album, year string) {
	t = Track{Path: p, Ext: strings.ToLower(filepath.Ext(p))}
	if m := readTags(p); m != nil {
		t.Title, t.Artist = strings.TrimSpace(m.Title()), strings.TrimSpace(m.Artist())
		t.Number, _ = m.Track()
		t.Disc, _ = m.Disc()
		albumArtist, album = strings.TrimSpace(m.AlbumArtist()), strings.TrimSpace(m.Album())
		if y := m.Year(); y > 0 {
			year = strconv.Itoa(y)
		}
	}
	var dirs []string
	if rel, err := filepath.Rel(root, filepath.Dir(p)); err == nil && rel != "." {
		dirs = strings.Split(filepath.ToSlash(rel), "/")
	}
	if len(dirs) >= 2 {
		if t.Artist == "" {
			t.Artist = dirs[len(dirs)-2]
		}
		if album == "" {
			album = dirs[len(dirs)-1]
		}
	}
	if t.Title == "" {
		name := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
		if m := numberedRe.FindStringSubmatch(name); m != nil {
			if t.Number == 0 {
				t.Number = leadingInt(m[1])
			}
			name = m[2]
		}
		if a, rest, ok := strings.Cut(name, " - "); ok && t.Artist == "" {
			t.Artist, name = strings.TrimSpace(a), strings.TrimSpace(rest)
		}
		t.Title = name
	}
	if albumArtist == "" {
		albumArtist = t.Artist
	}
	if t.Artist == "" {
		t.Artist = albumArtist
	}
	return t, albumArtist, album, year
}

func readTags(p string) (m tag.Metadata) {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	defer func() {
		if recover() != nil {
			m = nil
		}
	}()
	m, err = tag.ReadFrom(f)
	if err != nil {
		return nil
	}
	return m
}

func (l *Local) Search(ctx context.Context, text string, limit int) ([]Album, error) {
	if err := l.scan(ctx); err != nil {
		return nil, err
	}
	words := strings.Fields(Fold(text))
	if len(words) == 0 {
		return nil, nil
	}
	var out []Album
	for _, a := range l.albums {
		hay := Fold(a.Artist + " " + a.Title)
		for _, t := range a.Tracks {
			hay += " " + Fold(t.Artist+" "+t.Title)
		}
		ok := true
		for _, w := range words {
			ok = ok && strings.Contains(hay, w)
		}
		if ok {
			out = append(out, a)
		}
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (l *Local) Album(ctx context.Context, id string) (*Album, error) {
	if err := l.scan(ctx); err != nil {
		return nil, err
	}
	for i := range l.albums {
		if sameName(l.albums[i].ID, id) {
			return &l.albums[i], nil
		}
	}
	return nil, fmt.Errorf("local: não encontrei o álbum %q", id)
}

func (l *Local) ArtistAlbums(ctx context.Context, artist string, limit int) ([]Album, error) {
	if err := l.scan(ctx); err != nil {
		return nil, err
	}
	var out []Album
	for _, a := range l.albums {
		if len(out) == limit {
			break
		}
		if keepArtist(&a, artist) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (l *Local) Fetch(_ context.Context, t Track, dst *os.File) error {
	src, err := os.Open(t.Path)
	if err != nil {
		return err
	}
	defer src.Close()
	_, err = io.Copy(dst, src)
	return err
}
