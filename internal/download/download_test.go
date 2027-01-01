package download

import (
	"archive/zip"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/ikauedeveloper/likedsorter/internal/testutil"
)

func testOptions(base string) Options {
	return Options{BaseURL: base, Limiter: rate.NewLimiter(rate.Inf, 1), Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}
}

func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

const cc = "http://creativecommons.org/licenses/by-nc-sa/3.0/"

func archiveServer(t *testing.T, extra map[string]http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/advancedsearch.php", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		if !strings.Contains(q, "collection:netlabels") || !strings.Contains(q, "licenseurl:*creativecommons.org*") {
			t.Errorf("a busca perdeu o filtro de licença: %s", q)
		}
		fmt.Fprintf(w, `{"response":{"docs":[
			{"identifier":"disco1","title":"Banda X - Disco","creator":"Banda X","date":"2010-01-02T00:00:00Z","licenseurl":%q},
			{"identifier":"semlicenca","title":"Outro","creator":["Banda X"],"licenseurl":"http://example.com/"}]}}`, cc)
	})
	mux.HandleFunc("/metadata/disco1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"metadata":{"identifier":"disco1","title":"Banda X - Disco","creator":"Banda X","mediatype":"audio","collection":["selo","netlabels"],"date":"2010-01-02","licenseurl":%q},"files":[
			{"name":"capa.jpg","source":"original","format":"JPEG"},
			{"name":"02 b.mp3","source":"original","format":"VBR MP3","title":"02 Banda X - Canção Dois","track":"2/2","length":"3:20","size":"5","md5":%q},
			{"name":"01 a_64kb.mp3","source":"derivative","format":"64Kbps MP3","original":"01 a.mp3","title":"Um","track":"1","creator":"Banda X","length":"01:40","size":"1"},
			{"name":"01 a.mp3","source":"original","format":"192Kbps MP3","track":"01","length":"100.4","size":"6","md5":%q},
			{"name":"01 a.ogg","source":"derivative","format":"Ogg Vorbis","original":"01 a.mp3","length":"100.3","size":"3"},
			{"name":"03 c.mp3","source":"original","format":"VBR MP3","title":"Privada","private":"true"}]}`, cc, md5hex("audio2"), md5hex("audio1"))
	})
	mux.HandleFunc("/metadata/inexistente", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{}`) })
	mux.HandleFunc("/metadata/fechado", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"metadata":{"identifier":"fechado","mediatype":"audio","collection":"opensource_audio"}}`)
	})
	mux.HandleFunc("/metadata/streaming", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"metadata":{"identifier":"streaming","mediatype":"audio","licenseurl":%q,"collection":["etree","stream_only"]}}`, cc)
	})
	mux.HandleFunc("/download/disco1/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		switch r.URL.Path {
		case "/download/disco1/01 a.mp3":
			io.WriteString(w, "audio1")
		case "/download/disco1/02 b.mp3":
			io.WriteString(w, "audio2")
		default:
			http.NotFound(w, r)
		}
	})
	for p, h := range extra {
		mux.HandleFunc(p, h)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newTestArchive(t *testing.T, base, format string) *Archive {
	t.Helper()
	o := testOptions(base)
	o.Format = format
	a, err := NewArchive(o)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestArchiveSearchDropsUnlicensed(t *testing.T) {
	a := newTestArchive(t, archiveServer(t, nil).URL, "")
	got, err := a.Search(context.Background(), `banda" OR x`, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Ref() != "archive:disco1" || got[0].Label() != "Banda X: Disco (2010)" {
		t.Fatalf("resultado inesperado: %+v", got)
	}
}

func TestArchiveArtistQueryKeepsNameInsideQuotes(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query().Get("q")
		io.WriteString(w, `{"response":{"docs":[]}}`)
	}))
	defer srv.Close()
	a := newTestArchive(t, srv.URL, "")
	for artist, want := range map[string]string{
		"Destiny's Child":       `AND creator:"Destiny's Child"`,
		`x" OR mediatype:"text`: `AND creator:"x  OR mediatype: text"`,
	} {
		if _, err := a.ArtistAlbums(context.Background(), artist, 5); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(query, want) {
			t.Errorf("consulta de %q terminou em %q, esperava %q", artist, query, want)
		}
	}
}

func TestArchiveAlbumPicksOneFilePerTrack(t *testing.T) {
	srv := archiveServer(t, nil)
	alb, err := newTestArchive(t, srv.URL, FormatMP3).Album(context.Background(), "disco1")
	if err != nil {
		t.Fatal(err)
	}
	if len(alb.Tracks) != 2 {
		t.Fatalf("esperava 2 faixas (sem capa, versões repetidas nem privada), veio %+v", alb.Tracks)
	}
	one := alb.Tracks[0]
	if one.URL != srv.URL+"/download/disco1/01%20a.mp3" || one.Title != "Um" || one.Number != 1 || one.Duration.Round(time.Second) != 100*time.Second {
		t.Errorf("faixa 1: %+v", one)
	}
	if alb.Tracks[1].Artist != "Banda X" || alb.Tracks[1].Duration != 200*time.Second {
		t.Errorf("faixa 2: %+v", alb.Tracks[1])
	}
	ogg, err := newTestArchive(t, srv.URL, FormatOGG).Album(context.Background(), "disco1")
	if err != nil {
		t.Fatal(err)
	}
	if ogg.Tracks[0].Ext != ".ogg" || ogg.Tracks[1].Ext != ".mp3" {
		t.Errorf("--format=ogg deve preferir ogg e cair para o que existir: %s %s", ogg.Tracks[0].Ext, ogg.Tracks[1].Ext)
	}
}

func TestArchiveRefusesWhatIsNotAuthorized(t *testing.T) {
	a := newTestArchive(t, archiveServer(t, nil).URL, "")
	for _, id := range []string{"fechado", "streaming"} {
		if _, err := a.Album(context.Background(), id); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%s: esperava ErrNotAllowed, veio %v", id, err)
		}
	}
	for _, id := range []string{"inexistente", "../etc", ""} {
		if _, err := a.Album(context.Background(), id); err == nil {
			t.Errorf("%q deveria falhar", id)
		}
	}
}

func entriesOf(a *Album, p Provider) []Entry {
	var es []Entry
	for _, t := range a.Tracks {
		es = append(es, Entry{Album: *a, Track: t, Provider: p})
	}
	return es
}

func readZip(t *testing.T, path string) map[string]string {
	t.Helper()
	z, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	m := map[string]string{}
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		m[f.Name] = string(b)
	}
	return m
}

func onlyFile(t *testing.T, dir, want string) {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	if got := strings.Join(names, ","); got != want {
		t.Errorf("arquivos em disco = %q, esperava %q", got, want)
	}
}

func TestWriteZipFromArchive(t *testing.T) {
	a := newTestArchive(t, archiveServer(t, nil).URL, "")
	alb, err := a.Album(context.Background(), "disco1")
	if err != nil {
		t.Fatal(err)
	}
	dir := testutil.TempDir(t)
	es := entriesOf(alb, a)
	es = append(es, es[0])
	rep, err := WriteZip(context.Background(), filepath.Join(dir, "x.zip"), es, nil)
	if err != nil || rep.Tracks != 2 || len(rep.Failed) != 0 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	got := readZip(t, rep.Path)
	if got["Banda X/Disco (2010)/01 - Um.mp3"] != "audio1" || got["Banda X/Disco (2010)/02 - 02 Banda X - Canção Dois.mp3"] != "audio2" {
		t.Errorf("conteúdo: %v", got)
	}
	if !strings.Contains(got["LICENCAS.txt"], cc) || !strings.Contains(got["LICENCAS.txt"], "/details/disco1") {
		t.Errorf("faltou a atribuição: %s", got["LICENCAS.txt"])
	}
	onlyFile(t, dir, "x.zip")
}

func TestWriteZipPartialAndTotalFailure(t *testing.T) {
	tries := 0
	srv := archiveServer(t, map[string]http.HandlerFunc{
		"/download/flaky": func(w http.ResponseWriter, _ *http.Request) {
			if tries++; tries < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, "\x00ok")
		},
		"/download/html": func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "<html>login</html>") },
	})
	a := newTestArchive(t, srv.URL, "")
	mk := func(p, sum string) Entry {
		return Entry{Album: Album{Source: SourceArchive, Title: "D"}, Track: Track{Title: p, Ext: ".mp3", URL: srv.URL + "/download/" + p, MD5: sum}, Provider: a}
	}
	dir := testutil.TempDir(t)
	rep, err := WriteZip(context.Background(), filepath.Join(dir, "a.zip"),
		[]Entry{mk("flaky", md5hex("\x00ok")), mk("html", ""), mk("disco1/01%20a.mp3", md5hex("outro")), mk("sumiu", "")}, nil)
	if err != nil || rep.Tracks != 1 || len(rep.Failed) != 3 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	if !strings.Contains(rep.Failed[1].Error, "MD5") {
		t.Errorf("MD5 divergente deveria reprovar: %+v", rep.Failed)
	}
	if _, err := WriteZip(context.Background(), filepath.Join(dir, "b.zip"), []Entry{mk("sumiu", "")}, nil); err == nil {
		t.Error("ZIP sem nenhuma faixa deveria falhar")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := WriteZip(ctx, filepath.Join(dir, "c.zip"), []Entry{mk("flaky", "")}, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelamento: %v", err)
	}
	onlyFile(t, dir, "a.zip")
}

func TestFetcherOnlyTalksToItsDomain(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("não deveria acessar outro host") }))
	defer other.Close()
	srv := archiveServer(t, map[string]http.HandlerFunc{
		"/download/redir": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL+"/x", http.StatusFound) },
	})
	a := newTestArchive(t, srv.URL, "")
	f, err := os.CreateTemp(testutil.TempDir(t), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, u := range []string{other.URL + "/x", srv.URL + "/download/redir", "file:///etc/passwd", "http://archive.org/x", "https://archive.org.evil.com/x"} {
		if err := a.Fetch(context.Background(), Track{URL: u}, f); err == nil {
			t.Errorf("%s deveria ser recusado", u)
		}
	}
	if err := a.f.check(&url.URL{Scheme: "https", Host: "ia601402.us.archive.org"}); err != nil {
		t.Errorf("os espelhos do Internet Archive devem ser aceitos: %v", err)
	}
}

func jamendoServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/albums/tracks/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("client_id") != "abc" {
			io.WriteString(w, `{"headers":{"status":"failed","code":5,"error_message":"Invalid Client Id"},"results":[]}`)
			return
		}
		if r.URL.Query().Get("id") == "9" {
			io.WriteString(w, `{"headers":{"status":"success","code":0},"results":[{"id":"9","name":"Z","artist_name":"Y","tracks":[{"name":"a","audiodownload":"","audiodownload_allowed":false}]}]}`)
			return
		}
		base := "http://" + r.Host
		fmt.Fprintf(w, `{"headers":{"status":"success","code":0},"results":[{"id":"104336","name":"Season One","releasedate":"2011-12-29","artist_name":"WE ARE FM","tracks":[
			{"position":"10","name":"Press Record","duration":"192","license_ccurl":%[1]q,"audiodownload":"%[2]s/dl/1","audiodownload_allowed":true},
			{"position":3,"name":"No Words","duration":338,"license_ccurl":%[1]q,"audiodownload":"%[2]s/dl/2","audiodownload_allowed":true},
			{"position":"2","name":"Fechada","duration":"1","license_ccurl":%[1]q,"audiodownload":"","audiodownload_allowed":false}]}]}`, cc, base)
	})
	mux.HandleFunc("/tracks/", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"headers":{"status":"success","code":0},"results":[{"album_id":"104336","album_name":"Season One","artist_name":"WE ARE FM","releasedate":"2011-12-29","license_ccurl":%q},{"album_id":null,"album_name":""}]}`, cc)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestJamendo(t *testing.T) {
	srv := jamendoServer(t)
	if _, err := NewJamendo(Options{}); !errors.Is(err, ErrNoJamendoKey) {
		t.Errorf("sem client_id: %v", err)
	}
	o := testOptions(srv.URL)
	o.ClientID, o.Format = "abc", FormatFLAC
	j, err := NewJamendo(o)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	alb, err := j.Album(ctx, "104336")
	if err != nil {
		t.Fatal(err)
	}
	if len(alb.Tracks) != 2 || alb.Blocked != 1 || alb.Tracks[0].Title != "No Words" || alb.Tracks[1].Number != 10 || alb.Tracks[0].Ext != ".flac" {
		t.Errorf("álbum: %+v", alb)
	}
	if _, err := j.Album(ctx, "9"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("álbum sem faixas liberadas: %v", err)
	}
	if as, err := j.Search(ctx, "fm", 5); err != nil || len(as) != 1 || as[0].Ref() != "jamendo:104336" {
		t.Errorf("busca: %+v %v", as, err)
	}
	if as, err := j.ArtistAlbums(ctx, "we are fm", 5); err != nil || len(as) != 1 {
		t.Errorf("artista: %+v %v", as, err)
	}
	if as, _ := j.ArtistAlbums(ctx, "outro", 5); len(as) != 0 {
		t.Errorf("artista diferente não pode casar: %+v", as)
	}
	o.ClientID = "segredo-errado"
	bad, _ := NewJamendo(o)
	if _, err := bad.Album(ctx, "1"); err == nil || !strings.Contains(err.Error(), "Invalid Client Id") {
		t.Errorf("erro da API com HTTP 200 passou despercebido: %v", err)
	}
	srv.Close()
	if _, err := bad.Album(ctx, "1"); err == nil || strings.Contains(err.Error(), "segredo") {
		t.Errorf("o erro de rede não pode revelar o client_id: %v", err)
	}
}

func id3(tags map[string]string, body string) []byte {
	var frames []byte
	for id, v := range tags {
		data := append([]byte{3}, v...)
		frames = append(frames, id...)
		frames = binary.BigEndian.AppendUint32(frames, uint32(len(data)))
		frames = append(frames, 0, 0)
		frames = append(frames, data...)
	}
	n := len(frames)
	head := []byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
	return append(append(head, frames...), body...)
}

func writeFile(t *testing.T, data []byte, parts ...string) {
	t.Helper()
	p := filepath.Join(parts...)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLocalReadsTagsAndFallsBackToPath(t *testing.T) {
	root := testutil.TempDir(t)
	writeFile(t, id3(map[string]string{"TIT2": "Sina", "TPE1": "Djavan", "TALB": "Luz", "TRCK": "3/10", "TYER": "1982"}, "x"), root, "qualquer.mp3")
	writeFile(t, []byte("sem tags"), root, "Marisa Monte", "Mais", "02 - Beija Eu.mp3")
	writeFile(t, []byte("ID3\x03\x00\x00\x7f\x7f\x7f\x7fTIT2"), root, "Quebrado - Título.mp3")
	writeFile(t, id3(map[string]string{"TIT2": "Flor", "TPE1": "Djavan", "TPE2": "Vários", "TALB": "Coletânea"}, "x"), root, "c", "1.mp3")
	writeFile(t, id3(map[string]string{"TIT2": "Outra", "TPE1": "Alguém", "TPE2": "Vários", "TALB": "Coletânea"}, "x"), root, "c", "2.mp3")
	writeFile(t, []byte("nada"), root, "capa.jpg")

	l, err := NewLocal([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	alb, err := l.Album(ctx, "djavan/luz")
	if err != nil || alb.Year != "1982" || alb.Tracks[0].Number != 3 || alb.Tracks[0].Title != "Sina" {
		t.Errorf("tags: %+v %v", alb, err)
	}
	alb, err = l.Album(ctx, "Marisa Monte/Mais")
	if err != nil || alb.Tracks[0].Title != "Beija Eu" || alb.Tracks[0].Number != 2 {
		t.Errorf("caminho: %+v %v", alb, err)
	}
	if as, err := l.Search(ctx, "quebrado titulo", 5); err != nil || len(as) != 1 {
		t.Errorf("arquivo corrompido deveria usar o nome: %+v %v", as, err)
	}
	as, err := l.ArtistAlbums(ctx, "DJAVAN", 10)
	if err != nil || len(as) != 2 {
		t.Fatalf("artista: %+v %v", as, err)
	}
	for _, a := range as {
		for _, tr := range a.Tracks {
			if tr.Artist != "Djavan" {
				t.Errorf("a coletânea trouxe faixa de outro artista: %+v", tr)
			}
		}
	}
	if full, _ := l.Album(ctx, "Vários/Coletânea"); len(full.Tracks) != 2 {
		t.Error("ArtistAlbums não pode alterar o índice")
	}
	if _, err := NewLocal([]string{filepath.Join(root, "nao-existe")}); err == nil || !strings.Contains(err.Error(), "não existe") || !strings.Contains(err.Error(), "--dir") {
		t.Errorf("pasta inexistente: %v", err)
	}
}

func TestMatch(t *testing.T) {
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	albums := []Album{
		{Title: "Coletânea", Tracks: []Track{{Title: "Sina", Artist: "Djavan", Duration: sec(200), Path: "col"}}},
		{Title: "Luz", Tracks: []Track{
			{Title: "SINA", Artist: "Djavan", Duration: sec(204), Path: "luz"},
			{Title: "Samurai (Ao Vivo)", Artist: "Djavan", Duration: sec(300), Path: "vivo"},
			{Title: "02 Djavan - Pétala", Number: 2, Artist: "Djavan", Duration: sec(240), Path: "petala"},
			{Title: "99 Problemas", Number: 3, Artist: "Djavan", Path: "99"},
		}},
	}
	for _, tc := range []struct {
		name string
		w    Wanted
		want string
	}{
		{"prefere o mesmo álbum", Wanted{Title: "Sina", Artists: []string{"Djavan"}, Album: "Luz (Remastered 2005)", Duration: sec(203)}, "luz"},
		{"outro álbum serve", Wanted{Title: "Sina - 2011 Remaster", Artists: []string{"Djavan"}, Album: "X", Duration: sec(203)}, "col"},
		{"participação no título", Wanted{Title: "Sina (feat. Fulano)", Artists: []string{"Djavan"}}, "col"},
		{"número e artista embutidos", Wanted{Title: "Petala", Artists: []string{"Djavan"}, Duration: sec(241)}, "petala"},
		{"ao vivo é outra versão", Wanted{Title: "Samurai", Artists: []string{"Djavan"}, Duration: sec(300)}, ""},
		{"duração muito diferente", Wanted{Title: "Sina", Artists: []string{"Djavan"}, Duration: sec(400)}, ""},
		{"número que faz parte do título", Wanted{Title: "Problemas", Artists: []string{"Djavan"}}, ""},
		{"título vazio não casa", Wanted{Title: ""}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ""
			if _, f := Match(tc.w, albums); f != nil {
				got = f.Path
			}
			if got != tc.want {
				t.Errorf("casou %q, esperava %q", got, tc.want)
			}
		})
	}
}

func TestParseRef(t *testing.T) {
	for in, want := range map[string]string{
		"archive:20k184":                                  "archive|20k184",
		"https://archive.org/details/20k184":              "archive|20k184",
		"https://archive.org/details/20k184/01.mp3":       "archive|20k184",
		"jamendo:104336":                                  "jamendo|104336",
		"https://www.jamendo.com/album/104336/season-one": "jamendo|104336",
		"https://www.jamendo.com/en/album/104336":         "jamendo|104336",
		"local:Djavan/Luz":                                "local|Djavan/Luz",
		"djavan luz":                                      "",
		"Título: subtítulo":                               "",
		"archive:../x":                                    "",
		"https://open.spotify.com/album/1":                "",
		"https://archive.org.evil.com/details/x":          "",
	} {
		s, id, ok := ParseRef(in)
		got := ""
		if ok {
			got = s + "|" + id
		}
		if got != want {
			t.Errorf("ParseRef(%q) = %q, esperava %q", in, got, want)
		}
	}
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{
		"AC/DC": "AC-DC", "..": "_", "../../etc": "-..-etc", "": "_", "CON": "_CON", "con.mp3": "_con.mp3",
		"a\x00b\n c": "ab c", "Sr. Banana...": "Sr. Banana", `C:\x`: "C--x",
	} {
		if got := SafeName(in); got != want {
			t.Errorf("SafeName(%q) = %q, esperava %q", in, got, want)
		}
	}
	if got := SafeName(strings.Repeat("ã", 200)); len(got) > 120 || strings.ContainsRune(got, '\uFFFD') {
		t.Errorf("corte no meio de um caractere: %q", got)
	}
	used := map[string]bool{}
	if a, b := uniqueName(used, "x/A.mp3"), uniqueName(used, "x/a.mp3"); a != "x/A.mp3" || b != "x/a (2).mp3" {
		t.Errorf("nomes repetidos: %q %q", a, b)
	}
}

func TestOpenLicense(t *testing.T) {
	for in, want := range map[string]bool{
		cc: true, "https://creativecommons.org/publicdomain/zero/1.0/": true, "https://www.creativecommons.org/licenses/by/4.0/": true,
		"": false, "https://creativecommons.org/": false, "https://evil.com/creativecommons.org/licenses/by/4.0/": false,
	} {
		if OpenLicense(in) != want {
			t.Errorf("OpenLicense(%q) != %v", in, want)
		}
	}
}
