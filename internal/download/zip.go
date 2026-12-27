package download

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type Entry struct {
	Album    Album
	Track    Track
	Provider Provider
}

type Failure struct {
	Track string `json:"track"`
	Error string `json:"error"`
}

type Report struct {
	Path   string    `json:"path"`
	Tracks int       `json:"tracks"`
	Bytes  int64     `json:"bytes"`
	Failed []Failure `json:"failed"`
}

func SafeName(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case strings.ContainsRune(`<>:"/\|?*`, r):
			return '-'
		case unicode.IsControl(r) || r == utf8.RuneError:
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		cut := 120
		for !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	s = strings.Trim(s, " .")
	base, _, _ := strings.Cut(strings.ToUpper(s), ".")
	switch base {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		s = "_" + s
	}
	if s == "" {
		return "_"
	}
	return s
}

func entryName(e Entry) string {
	artist, album := e.Album.Artist, e.Album.Title
	if artist == "" {
		artist = "Artista desconhecido"
	}
	if album == "" {
		album = "Avulsas"
	} else if e.Album.Year != "" && !strings.Contains(album, e.Album.Year) {
		album += " (" + e.Album.Year + ")"
	}
	title := e.Track.Title
	switch {
	case e.Track.Disc > 1:
		title = fmt.Sprintf("%d-%02d - %s", e.Track.Disc, e.Track.Number, title)
	case e.Track.Number > 0:
		title = fmt.Sprintf("%02d - %s", e.Track.Number, title)
	}
	return SafeName(artist) + "/" + SafeName(album) + "/" + SafeName(title) + e.Track.Ext
}

func uniqueName(used map[string]bool, name string) string {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; used[strings.ToLower(name)]; i++ {
		name = fmt.Sprintf("%s (%d)%s", stem, i, ext)
	}
	used[strings.ToLower(name)] = true
	return name
}

func WriteZip(ctx context.Context, path string, entries []Entry, progress func(done, total int)) (rep Report, err error) {
	rep = Report{Path: path, Failed: []Failure{}}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return rep, err
	}
	out, err := os.CreateTemp(dir, ".likedsorter-*.zip.part")
	if err != nil {
		return rep, err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	tmp, err := os.CreateTemp(dir, ".likedsorter-*.audio.part")
	if err != nil {
		return rep, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	zw := zip.NewWriter(out)
	used, seen := map[string]bool{"licencas.txt": true}, map[string]bool{}
	var credits strings.Builder
	for i, e := range entries {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if progress != nil {
			progress(i, len(entries))
		}
		if seen[e.Track.key()] {
			continue
		}
		seen[e.Track.key()] = true

		n, err := fetchTo(ctx, e, tmp)
		if err != nil {
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
			rep.Failed = append(rep.Failed, Failure{Track: e.Track.Artist + ": " + e.Track.Title, Error: err.Error()})
			continue
		}
		name := uniqueName(used, entryName(e))
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: time.Now()})
		if err != nil {
			return rep, err
		}
		if _, err := io.Copy(w, tmp); err != nil {
			return rep, err
		}
		rep.Tracks++
		rep.Bytes += n
		credits.WriteString(credit(name, e))
	}
	if progress != nil {
		progress(len(entries), len(entries))
	}
	if rep.Tracks == 0 {
		if len(rep.Failed) > 0 {
			return rep, fmt.Errorf("nenhuma faixa pôde ser baixada; primeira falha: %s", rep.Failed[0].Error)
		}
		return rep, errors.New("nenhuma faixa para baixar")
	}

	w, err := zw.Create("LICENCAS.txt")
	if err != nil {
		return rep, err
	}
	const intro = "Licenças Creative Commons exigem citar o autor ao compartilhar; algumas proíbem uso comercial (nc) ou obras derivadas (nd).\n\n"
	if _, err := io.WriteString(w, intro+credits.String()); err != nil {
		return rep, err
	}
	if err := zw.Close(); err != nil {
		return rep, err
	}
	if err := out.Close(); err != nil {
		return rep, err
	}
	return rep, os.Rename(out.Name(), path)
}

func fetchTo(ctx context.Context, e Entry, tmp *os.File) (int64, error) {
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	if err := tmp.Truncate(0); err != nil {
		return 0, err
	}
	if err := e.Provider.Fetch(ctx, e.Track, tmp); err != nil {
		return 0, err
	}
	n, err := tmp.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	_, err = tmp.Seek(0, io.SeekStart)
	return n, err
}

func credit(name string, e Entry) string {
	if e.Album.Source == SourceLocal {
		return name + "\n  Origem: sua coleção\n\n"
	}
	return fmt.Sprintf("%s\n  Autor: %s\n  Licença: %s\n  Origem: %s\n\n", name, e.Track.Artist, e.Track.License, e.Album.Page)
}
