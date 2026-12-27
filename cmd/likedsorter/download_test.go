package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ikauedeveloper/likedsorter/internal/config"
	"github.com/ikauedeveloper/likedsorter/internal/download"
	"github.com/ikauedeveloper/likedsorter/internal/enrich"
	"github.com/ikauedeveloper/likedsorter/internal/spotify"
	"github.com/ikauedeveloper/likedsorter/internal/testutil"
)

type fakeSource struct {
	name    string
	albums  map[string][]download.Album
	err     error
	queries []string
}

func (f *fakeSource) Name() string { return f.name }
func (f *fakeSource) Search(context.Context, string, int) ([]download.Album, error) {
	return nil, f.err
}
func (f *fakeSource) Album(context.Context, string) (*download.Album, error) { return nil, f.err }
func (f *fakeSource) ArtistAlbums(_ context.Context, artist string, _ int) ([]download.Album, error) {
	f.queries = append(f.queries, artist)
	return f.albums[artist], f.err
}
func (f *fakeSource) Fetch(_ context.Context, t download.Track, dst *os.File) error {
	_, err := dst.WriteString(f.name + ":" + t.Title)
	return err
}

func fakeAlbum(source, artist, title string, tracks ...string) download.Album {
	a := download.Album{Source: source, Artist: artist, Title: title}
	for i, t := range tracks {
		a.Tracks = append(a.Tracks, download.Track{Number: i + 1, Title: t, Artist: artist, Ext: ".mp3", URL: source + title + t})
	}
	return a
}

func liked(id, artist, album, title, year string) spotify.SavedTrack {
	return spotify.SavedTrack{ID: id, Name: title, Artists: []spotify.Artist{{ID: artist, Name: artist}},
		Album: spotify.Album{Name: album, ReleaseDate: year}}
}

func zipNames(t *testing.T, dir string) string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return strings.Join(names, "|")
}

func TestZipLikedDividesAndReportsMissing(t *testing.T) {
	tracks := []spotify.SavedTrack{
		liked("1", "Djavan", "Luz", "Sina", "1982"),
		liked("2", "Djavan", "Luz", "Samurai", "1982"),
		liked("3", "Djavan", "Seduzir", "Seduzir", "1981"),
		liked("4", "Banda", "Disco", "Um", "2010"),
		liked("5", "Ninguém", "X", "Sem fonte", "2020"),
	}
	infos := map[string]enrich.Info{"Djavan": {Genres: []string{"mpb"}}, "Banda": {Genres: []string{"rock"}}}
	for _, tc := range []struct{ by, want string }{
		{"album", "Banda - Disco.zip|Djavan - Luz.zip|Djavan - Seduzir.zip"},
		{"artist", "Curtidas - Banda.zip|Curtidas - Djavan.zip"},
		{"macro-genre", "Curtidas - MPB.zip|Curtidas - Rock.zip"},
		{"decade", "Curtidas - Anos 2010.zip|Curtidas - Anos 80.zip"},
	} {
		t.Run(tc.by, func(t *testing.T) {
			t.Setenv("LIKEDSORTER_CONFIG_DIR", testutil.TempDir(t))
			mine := &fakeSource{name: "local", albums: map[string][]download.Album{"Djavan": {fakeAlbum("local", "Djavan", "Luz", "Sina", "Samurai")}}}
			web := &fakeSource{name: "archive", albums: map[string][]download.Album{
				"Djavan": {fakeAlbum("archive", "Djavan", "Seduzir", "Seduzir", "Sina")},
				"Banda":  {fakeAlbum("archive", "Banda", "Disco", "Um", "Dois")},
			}}
			group, err := likedGrouper(tc.by)
			if err != nil {
				t.Fatal(err)
			}
			dir := testutil.TempDir(t)
			missing := filepath.Join(testutil.TempDir(t), "faltam.txt")
			var out bytes.Buffer
			res, err := zipLiked(context.Background(), []download.Provider{mine, web}, tracks, infos, group, missing,
				downloadFlags{out: dir}, yesUI(true), &out)
			if err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}
			if got := zipNames(t, dir); got != tc.want {
				t.Errorf("ZIPs = %s\nesperava %s", got, tc.want)
			}
			total := 0
			for _, z := range res.Zips {
				total += z.Tracks
			}
			if total != 4 || len(res.Missing) != 1 || !strings.Contains(res.Missing[0], "Sem fonte") {
				t.Errorf("total=%d missing=%v", total, res.Missing)
			}
			if b, _ := os.ReadFile(missing); !strings.Contains(string(b), "Ninguém: Sem fonte (X)") {
				t.Errorf("--missing-out: %q", b)
			}
			if got := strings.Join(web.queries, ","); got != "Djavan,Banda,Ninguém" {
				t.Errorf("deveria consultar uma vez por artista que faltou: %s", got)
			}
		})
	}
	if _, err := likedGrouper("humor"); err == nil {
		t.Error("--zip-by inválido deveria falhar")
	}
}

func TestMatchLikedAbandonsBrokenSource(t *testing.T) {
	var tracks []spotify.SavedTrack
	for i := range 10 {
		tracks = append(tracks, liked(fmt.Sprint(i), fmt.Sprint("artista ", i), "a", "t", "2000"))
	}
	bad := &fakeSource{name: "archive", err: errors.New("fora do ar")}
	var out bytes.Buffer
	found, missing, err := matchLiked(context.Background(), []download.Provider{bad}, tracks, &out, func(string, int, int) {})
	if err != nil || len(found) != 0 || len(missing) != 10 {
		t.Fatalf("found=%d missing=%d err=%v", len(found), len(missing), err)
	}
	if len(bad.queries) != 3 || !strings.Contains(out.String(), "abandonada") {
		t.Errorf("consultas=%d saída=%q", len(bad.queries), out.String())
	}
}

func musicFolder(t *testing.T) string {
	t.Helper()
	root := testutil.TempDir(t)
	for _, p := range []string{"Djavan/Luz/01 - Sina.mp3", "Djavan/Luz/02 - Samurai.mp3", "Djavan/Seduzir/01 - Seduzir.flac"} {
		f := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(f), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestDownloadFromLocalFolder(t *testing.T) {
	t.Setenv("LIKEDSORTER_CONFIG_DIR", testutil.TempDir(t))
	t.Setenv(config.EnvClientID, "")
	root, dest := musicFolder(t), testutil.TempDir(t)
	local := []string{"--from=local", "--dir=" + root}
	ctx := context.Background()

	var out bytes.Buffer
	args := append([]string{"album", "luz", "djavan", "--out", dest, "--yes", "--json"}, local...)
	if err := runDownload(ctx, args, &out); err != nil {
		t.Fatal(err)
	}
	var res downloadResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("--json deve imprimir só JSON: %v\n%s", err, out.String())
	}
	if len(res.Zips) != 1 || res.Zips[0].Tracks != 2 || zipNames(t, dest) != "Djavan - Luz.zip" {
		t.Errorf("%+v / %s", res, zipNames(t, dest))
	}
	if err := runDownload(ctx, args, io.Discard); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("não pode sobrescrever sem --force: %v", err)
	}
	if err := runDownload(ctx, append(args, "--force"), io.Discard); err != nil {
		t.Errorf("--force: %v", err)
	}

	byAlbum := testutil.TempDir(t)
	if err := runDownload(ctx, append([]string{"artist", "djavan", "--zip-by=album", "--yes", "--out", byAlbum}, local...), io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := zipNames(t, byAlbum); got != "Djavan - Luz.zip|Djavan - Seduzir.zip" {
		t.Errorf("artist --zip-by=album: %s", got)
	}
	if err := runDownload(ctx, append([]string{"artist", "djavan", "--zip-by=album", "--yes", "--out", "um.zip"}, local...), io.Discard); err == nil {
		t.Error("vários ZIPs em um único arquivo deveria falhar")
	}

	refused := testutil.TempDir(t)
	no := func(io.Writer, bool) playlistUI { return yesUI(false) }
	if err := downloadWithUI(ctx, append([]string{"album", "local:Djavan/Luz", "--out", refused}, local...), io.Discard, no); err != nil {
		t.Fatal(err)
	}
	if got := zipNames(t, refused); got != "" {
		t.Errorf("resposta \"não\" criou %s", got)
	}
}

func TestDownloadRejectsBadInput(t *testing.T) {
	t.Setenv("LIKEDSORTER_CONFIG_DIR", testutil.TempDir(t))
	t.Setenv(config.EnvJamendo, "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "uso:"},
		{[]string{"tudo"}, "desconhecido"},
		{[]string{"album"}, "informe"},
		{[]string{"album", "https://open.spotify.com/album/4aawyAB9vmqN3uQ7FjRGTy"}, "não suportado"},
		{[]string{"album", "https://www.youtube.com/watch?v=x"}, "não suportado"},
		{[]string{"search", "x", "--from=jamendo"}, "JAMENDO_CLIENT_ID"},
		{[]string{"search", "x", "--from=youtube"}, "desconhecida"},
		{[]string{"search", "x", "--from=local"}, "--dir"},
		{[]string{"search", "x", "--format=wav"}, "--format"},
		{[]string{"artist", "x", "--zip-by=genre"}, "--zip-by"},
		{[]string{"liked", "sobra"}, "inesperado"},
	} {
		err := runDownload(context.Background(), tc.args, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: esperava %q, veio %v", tc.args, tc.want, err)
		}
	}
}

func TestMenuDownload(t *testing.T) {
	t.Setenv("LIKEDSORTER_CONFIG_DIR", testutil.TempDir(t))
	root, dest := musicFolder(t), testutil.TempDir(t)
	in := strings.Join([]string{"b", "1", "local:Djavan/Luz", root, dest, "t", "s", "", "0"}, "\n") + "\n"
	var out bytes.Buffer
	if err := newMenu(context.Background(), strings.NewReader(in), &out, globals{}).loop(); err != nil {
		t.Fatal(err)
	}
	if got := zipNames(t, dest); got != "Djavan - Luz.zip" {
		t.Errorf("ZIPs = %q\n%s", got, out.String())
	}
}

func TestSetupJamendoClientID(t *testing.T) {
	dir := testutil.TempDir(t)
	t.Setenv("LIKEDSORTER_CONFIG_DIR", dir)
	if err := runSetup([]string{"--jamendo-client-id", "abc12345"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	vals, err := config.ReadEnvFile(filepath.Join(dir, ".env"))
	if err != nil || vals[config.EnvJamendo] != "abc12345" {
		t.Errorf(".env: %v %v", vals, err)
	}
	if err := runSetup([]string{"--unset", "jamendo-client-id"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
}
