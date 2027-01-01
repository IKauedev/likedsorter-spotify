package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ikauedeveloper/likedsorter/internal/config"
	"github.com/ikauedeveloper/likedsorter/internal/download"
	"github.com/ikauedeveloper/likedsorter/internal/enrich"
	"github.com/ikauedeveloper/likedsorter/internal/filter"
	"github.com/ikauedeveloper/likedsorter/internal/grouping"
	"github.com/ikauedeveloper/likedsorter/internal/spotify"
)

const downloadUsage = `uso:
  likedsorter download search "texto"                       procura álbuns que podem ser baixados
  likedsorter download album REF|"texto" [--pick]           baixa um álbum em um ZIP
  likedsorter download artist "Nome" [--zip-by all|album]   baixa os álbuns de um artista
  likedsorter download liked [--zip-by all|album|artist|genre|macro-genre|decade|year] [filtros]
                                                            baixa as curtidas que as fontes têm
  likedsorter download permissions [list|allow|revoke]      vê, libera ou revoga as permissões salvas
  Fontes (--from): archive, jamendo, local (exige --dir PASTA). Detalhes: likedsorter help baixar`

const (
	zipByAll   = "all"
	zipByAlbum = "album"
)

type downloadFlags struct {
	from, dir, format, out string
	force, yes             bool
}

func (d *downloadFlags) register(fl *flag.FlagSet) {
	fl.StringVar(&d.from, "from", "", "fontes em ordem de prioridade: local,jamendo,archive (padrão: todas as configuradas)")
	fl.StringVar(&d.dir, "dir", "", "pasta(s) da sua coleção de música, para a fonte local (separe por vírgula)")
	fl.StringVar(&d.format, "format", download.FormatMP3, "formato preferido: mp3 | flac | ogg (a fonte local copia o arquivo como está)")
	fl.BoolVar(&d.yes, "yes", false, "não pedir permissão nem confirmação")
}

func (d *downloadFlags) registerZip(fl *flag.FlagSet) {
	fl.StringVar(&d.out, "out", ".", "pasta de destino, ou o nome do arquivo .zip")
	fl.BoolVar(&d.force, "force", false, "sobrescrever o ZIP se já existir")
}

func (d *downloadFlags) dirs() []string {
	var out []string
	for _, x := range strings.Split(d.dir, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func (d *downloadFlags) singleFile() bool { return strings.EqualFold(filepath.Ext(d.out), ".zip") }

func (d *downloadFlags) providers() ([]download.Provider, error) {
	switch d.format {
	case download.FormatMP3, download.FormatFLAC, download.FormatOGG:
	default:
		return nil, fmt.Errorf("--format %q inválido (use mp3, flac ou ogg)", d.format)
	}
	cfg, err := config.Load()
	if err != nil && !errors.Is(err, config.ErrMissingClientID) {
		return nil, err
	}
	names := filter.SplitList(d.from)
	if len(names) == 0 {
		if d.dir != "" {
			names = append(names, download.SourceLocal)
		}
		if cfg.JamendoID != "" {
			names = append(names, download.SourceJamendo)
		}
		names = append(names, download.SourceArchive)
	}
	opt := download.Options{Format: d.format, UserAgent: fmt.Sprintf("likedsorter/%s (+%s)", version, config.DefaultContact)}
	var ps []download.Provider
	for _, n := range names {
		var p download.Provider
		var err error
		switch n {
		case download.SourceArchive:
			p, err = download.NewArchive(opt)
		case download.SourceJamendo:
			jo := opt
			jo.ClientID = cfg.JamendoID
			if p, err = download.NewJamendo(jo); errors.Is(err, download.ErrNoJamendoKey) {
				err = fmt.Errorf("%w: crie um gratuito em https://devportal.jamendo.com e rode `likedsorter setup --jamendo-client-id ID`", err)
			}
		case download.SourceLocal:
			dirs := d.dirs()
			if len(dirs) == 0 {
				return nil, errors.New("a fonte local exige --dir PASTA (onde ficam suas músicas)")
			}
			p, err = download.NewLocal(dirs)
		default:
			return nil, fmt.Errorf("fonte %q desconhecida em --from (use archive, jamendo ou local)", n)
		}
		if err != nil {
			return nil, err
		}
		ps = append(ps, p)
	}
	return ps, nil
}

func parseMixed(fl *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fl.Parse(args); err != nil {
			return nil, err
		}
		if fl.NArg() == 0 {
			return pos, nil
		}
		pos, args = append(pos, fl.Arg(0)), fl.Args()[1:]
	}
}

func runDownload(ctx context.Context, args []string, out io.Writer) error {
	return downloadWithUI(ctx, args, out, terminalUI)
}

func downloadWithUI(ctx context.Context, args []string, out io.Writer, ui func(io.Writer, bool) playlistUI) error {
	if len(args) == 0 {
		return errors.New(downloadUsage)
	}
	cmds := map[string]func(context.Context, []string, io.Writer, func(io.Writer, bool) playlistUI) (any, error){
		"search": downloadSearch, "album": downloadAlbum, "artist": downloadArtist, "liked": downloadLiked,
		"permissions": downloadPermissions,
	}
	fn, ok := cmds[args[0]]
	if !ok {
		return fmt.Errorf("subcomando download desconhecido %q\n%s", args[0], downloadUsage)
	}
	return withJSON(args[1:], out, func(a []string, text io.Writer) (any, error) { return fn(ctx, a, text, ui) })
}

type albumJSON struct {
	Ref     string `json:"ref"`
	Title   string `json:"title"`
	Artist  string `json:"artist"`
	Year    string `json:"year"`
	License string `json:"license"`
	Page    string `json:"page"`
}

func searchAll(ctx context.Context, ps []download.Provider, text string, limit int, out io.Writer) ([]download.Album, error) {
	var all []download.Album
	var last error
	failed := 0
	for _, p := range ps {
		as, err := p.Search(ctx, text, limit)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			fmt.Fprintf(out, "Aviso: a fonte %s falhou: %v\n", p.Name(), err)
			last = err
			failed++
			continue
		}
		all = append(all, as...)
	}
	if failed == len(ps) {
		return nil, last
	}
	return all, nil
}

func downloadSearch(ctx context.Context, args []string, out io.Writer, ui func(io.Writer, bool) playlistUI) (any, error) {
	fl := flag.NewFlagSet("download search", flag.ContinueOnError)
	var d downloadFlags
	d.register(fl)
	limit := fl.Int("limit", 10, "máximo de álbuns por fonte (até 50)")
	pos, err := parseMixed(fl, args)
	if err != nil {
		return nil, err
	}
	text := strings.Join(pos, " ")
	if text == "" {
		return nil, errors.New("informe o que procurar (artista, álbum ou música)")
	}
	ps, err := d.providers()
	if err != nil {
		return nil, err
	}
	if err := d.requestAccess(ps, false, ui(out, d.yes), out); err != nil {
		return nil, err
	}
	found, err := searchAll(ctx, ps, text, clampLimit(*limit), out)
	if err != nil {
		return nil, err
	}
	js := make([]albumJSON, len(found))
	for i, a := range found {
		js[i] = albumJSON{a.Ref(), a.Title, a.Artist, a.Year, a.License, a.Page}
	}
	if len(found) == 0 {
		fmt.Fprintln(out, "Sem resultados nas fontes que permitem download.")
		return js, nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "REFERÊNCIA\tÁLBUM")
	for _, a := range found {
		fmt.Fprintf(tw, "%s\t%s\n", a.Ref(), a.Label())
	}
	if err := tw.Flush(); err != nil {
		return nil, err
	}
	fmt.Fprintln(out, "\nPara baixar: likedsorter download album REFERÊNCIA")
	return js, nil
}

func clampLimit(n int) int { return min(max(n, 1), 50) }

func downloadAlbum(ctx context.Context, args []string, out io.Writer, ui func(io.Writer, bool) playlistUI) (any, error) {
	fl := flag.NewFlagSet("download album", flag.ContinueOnError)
	var d downloadFlags
	d.register(fl)
	d.registerZip(fl)
	pick := fl.Bool("pick", false, "escolher entre os resultados da busca (padrão: o primeiro)")
	pos, err := parseMixed(fl, args)
	if err != nil {
		return nil, err
	}
	text := strings.Join(pos, " ")
	if text == "" {
		return nil, errors.New("informe a referência, o link ou o nome do álbum")
	}
	src, id, isRef := download.ParseRef(text)
	if isRef {
		d.from = src
	} else if strings.Contains(text, "://") || strings.HasPrefix(text, "spotify:") {
		return nil, fmt.Errorf("link não suportado: %s\nSó dá para baixar de archive.org, jamendo.com ou da sua coleção (likedsorter help baixar)", text)
	}
	ps, err := d.providers()
	if err != nil {
		return nil, err
	}
	u := ui(out, d.yes)
	if err := d.requestAccess(ps, true, u, out); err != nil {
		return nil, err
	}
	p := ps[0]
	if !isRef {
		found, err := searchAll(ctx, ps, text, 10, out)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return nil, fmt.Errorf("nenhum álbum para %q nas fontes que permitem download", text)
		}
		chosen := 0
		if *pick && len(found) > 1 {
			labels := make([]string, len(found))
			for i, a := range found {
				labels[i] = a.Label() + "  [" + a.Ref() + "]"
			}
			if chosen, err = u.choose(fmt.Sprintf("Resultados para %q", text), labels); err != nil {
				return nil, err
			}
			if chosen < 0 {
				fmt.Fprintln(out, "Nada foi baixado.")
				return nil, nil
			}
		}
		id = found[chosen].ID
		p = ps[slices.IndexFunc(ps, func(p download.Provider) bool { return p.Name() == found[chosen].Source })]
	}
	alb, err := p.Album(ctx, id)
	if err != nil {
		return nil, err
	}
	if alb.Blocked > 0 {
		fmt.Fprintf(out, "Aviso: %d faixa(s) não liberadas para download pelo artista ficam de fora.\n", alb.Blocked)
	}
	j := zipJob{Name: zipName(alb.Artist, albumTitle(*alb))}
	for _, t := range alb.Tracks {
		j.Entries = append(j.Entries, download.Entry{Album: *alb, Track: t, Provider: p})
	}
	return saveZips(ctx, []zipJob{j}, d, u, out)
}

func downloadArtist(ctx context.Context, args []string, out io.Writer, ui func(io.Writer, bool) playlistUI) (any, error) {
	fl := flag.NewFlagSet("download artist", flag.ContinueOnError)
	var d downloadFlags
	d.register(fl)
	d.registerZip(fl)
	zipBy := fl.String("zip-by", zipByAll, "all (um ZIP com pastas por álbum) | album (um ZIP por álbum)")
	limit := fl.Int("limit", 20, "máximo de álbuns por fonte (até 50)")
	pos, err := parseMixed(fl, args)
	if err != nil {
		return nil, err
	}
	name := strings.Join(pos, " ")
	if name == "" {
		return nil, errors.New("informe o nome do artista")
	}
	if *zipBy != zipByAll && *zipBy != zipByAlbum {
		return nil, fmt.Errorf("--zip-by %q inválido para artist (use all ou album)", *zipBy)
	}
	ps, err := d.providers()
	if err != nil {
		return nil, err
	}
	u := ui(out, d.yes)
	if err := d.requestAccess(ps, true, u, out); err != nil {
		return nil, err
	}
	var entries []download.Entry
	var last error
	for _, p := range ps {
		as, err := p.ArtistAlbums(ctx, name, clampLimit(*limit))
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			fmt.Fprintf(out, "Aviso: a fonte %s falhou: %v\n", p.Name(), err)
			last = err
			continue
		}
		for _, a := range as {
			for _, t := range a.Tracks {
				entries = append(entries, download.Entry{Album: a, Track: t, Provider: p})
			}
		}
	}
	if len(entries) == 0 {
		if last != nil {
			return nil, last
		}
		return nil, fmt.Errorf("nada de %q nas fontes que permitem download", name)
	}
	if *zipBy == zipByAlbum {
		return saveZips(ctx, jobsBy(entries, func(e download.Entry) string { return zipName(e.Album.Artist, albumTitle(e.Album)) }), d, u, out)
	}
	return saveZips(ctx, []zipJob{{Name: zipName(name), Entries: entries}}, d, u, out)
}

type likedMatch struct {
	Track spotify.SavedTrack
	Entry download.Entry
}

func wantedFrom(t spotify.SavedTrack) download.Wanted {
	w := download.Wanted{Title: t.Name, Album: t.Album.Name, Duration: time.Duration(t.DurationMs) * time.Millisecond}
	for _, a := range t.Artists {
		w.Artists = append(w.Artists, a.Name)
	}
	return w
}

func matchLiked(ctx context.Context, ps []download.Provider, tracks []spotify.SavedTrack, out io.Writer,
	progress func(label string, done, total int)) (found []likedMatch, missing []spotify.SavedTrack, err error) {
	missing = tracks
	for _, p := range ps {
		byArtist := map[string][]spotify.SavedTrack{}
		var order []string
		for _, t := range missing {
			name := ""
			if len(t.Artists) > 0 {
				name = t.Artists[0].Name
			}
			if byArtist[name] == nil {
				order = append(order, name)
			}
			byArtist[name] = append(byArtist[name], t)
		}
		matched := map[string]bool{}
		consecutive := 0
		for i, name := range order {
			progress("Procurando em "+p.Name(), i, len(order))
			if name == "" {
				continue
			}
			as, err := p.ArtistAlbums(ctx, name, 30)
			if err != nil {
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				appLogger.Debug("busca por artista falhou", "fonte", p.Name(), "artista", name, "erro", err)
				if consecutive++; consecutive >= 3 {
					fmt.Fprintf(out, "Aviso: a fonte %s falhou 3 vezes seguidas e foi abandonada: %v\n", p.Name(), err)
					break
				}
				continue
			}
			consecutive = 0
			for _, t := range byArtist[name] {
				if a, f := download.Match(wantedFrom(t), as); f != nil {
					found = append(found, likedMatch{t, download.Entry{Album: *a, Track: *f, Provider: p}})
					matched[t.ID] = true
				}
			}
		}
		progress("Procurando em "+p.Name(), len(order), len(order))
		var rest []spotify.SavedTrack
		for _, t := range missing {
			if !matched[t.ID] {
				rest = append(rest, t)
			}
		}
		missing = rest
	}
	return found, missing, nil
}

func downloadLiked(ctx context.Context, args []string, out io.Writer, ui func(io.Writer, bool) playlistUI) (any, error) {
	fl := flag.NewFlagSet("download liked", flag.ContinueOnError)
	var d downloadFlags
	var df dataFlags
	var ff filterFlags
	d.register(fl)
	d.registerZip(fl)
	df.register(fl)
	ff.register(fl)
	zipBy := fl.String("zip-by", zipByAll, "como dividir os ZIPs: all | album | artist | genre | macro-genre | decade | year")
	album := fl.String("album", "", "só curtidas cujo álbum contenha este trecho")
	missingOut := fl.String("missing-out", "", "gravar neste arquivo as curtidas que nenhuma fonte tem")
	pos, err := parseMixed(fl, args)
	if err != nil {
		return nil, err
	}
	if len(pos) > 0 {
		return nil, fmt.Errorf("argumento inesperado %q (use --album, --filter-artist ou --filter-genre para escolher)", pos[0])
	}
	group, err := likedGrouper(*zipBy)
	if err != nil {
		return nil, err
	}
	flt, err := ff.build()
	if err != nil {
		return nil, err
	}
	ps, err := d.providers()
	if err != nil {
		return nil, err
	}
	u := ui(out, d.yes)
	if err := d.requestAccess(ps, true, u, out); err != nil {
		return nil, err
	}
	l, err := loadData(ctx, &df, needsGenres(*zipBy) || flt.NeedsGenres())
	if err != nil {
		return nil, err
	}
	tracks := flt.Apply(l.Sync.Tracks, l.Infos)
	if want := download.Fold(*album); want != "" {
		tracks = slices.DeleteFunc(slices.Clone(tracks), func(t spotify.SavedTrack) bool {
			return !strings.Contains(download.Fold(t.Album.Name), want)
		})
	}
	if len(tracks) == 0 {
		return nil, errors.New("nenhuma curtida corresponde aos filtros; confira --filter-artist, --filter-genre, --since e --album")
	}
	return zipLiked(ctx, ps, tracks, l.Infos, group, *missingOut, d, u, out)
}

type grouper func([]likedMatch, map[string]enrich.Info) ([]zipJob, error)

func zipLiked(ctx context.Context, ps []download.Provider, tracks []spotify.SavedTrack, infos map[string]enrich.Info,
	group grouper, missingOut string, d downloadFlags, ui playlistUI, out io.Writer) (*downloadResult, error) {
	found, missing, err := matchLiked(ctx, ps, tracks, out, stderrProgress())
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "Curtidas analisadas: %d | encontradas: %d | sem fonte que permita baixar: %d\n", len(tracks), len(found), len(missing))
	names := make([]string, len(missing))
	for i, t := range missing {
		names[i] = artistNames(t) + ": " + t.Name + " (" + t.Album.Name + ")"
	}
	if missingOut != "" {
		if err := os.WriteFile(missingOut, []byte(strings.Join(names, "\n")+"\n"), 0o600); err != nil {
			return nil, err
		}
		fmt.Fprintf(out, "Lista das que faltaram: %s\n", missingOut)
	}
	result := &downloadResult{Zips: []download.Report{}, Missing: names}
	if len(found) == 0 {
		fmt.Fprintln(out, "Nada para baixar. Se você já tem as músicas no computador, use --dir PASTA (likedsorter help baixar).")
		return result, nil
	}
	jobs, err := group(found, infos)
	if err != nil {
		return nil, err
	}
	saved, err := saveZips(ctx, jobs, d, ui, out)
	if err != nil {
		return nil, err
	}
	result.Zips = saved.Zips
	return result, nil
}

func likedGrouper(zipBy string) (grouper, error) {
	const prefix = "Curtidas"
	switch zipBy {
	case zipByAll:
		return func(ms []likedMatch, _ map[string]enrich.Info) ([]zipJob, error) {
			j := zipJob{Name: zipName(prefix, time.Now().Format("2006-01-02"))}
			for _, m := range ms {
				j.Entries = append(j.Entries, m.Entry)
			}
			return []zipJob{j}, nil
		}, nil
	case zipByAlbum:
		return func(ms []likedMatch, _ map[string]enrich.Info) ([]zipJob, error) {
			entries := make([]download.Entry, len(ms))
			for i, m := range ms {
				entries[i] = m.Entry
			}
			return jobsBy(entries, func(e download.Entry) string { return zipName(e.Album.Artist, albumTitle(e.Album)) }), nil
		}, nil
	case "artist", "genre", "macro-genre", "decade", "year":
	default:
		return nil, fmt.Errorf("--zip-by %q inválido (use all, album, artist, genre, macro-genre, decade ou year)", zipBy)
	}
	g := groupFlags{by: zipBy, macroMap: cur.MacroMap}
	opt, _, err := g.options(false)
	if err != nil {
		return nil, err
	}
	strat, err := grouping.New(zipBy, opt)
	if err != nil {
		return nil, err
	}
	return func(ms []likedMatch, infos map[string]enrich.Info) ([]zipJob, error) {
		byID := make(map[string]download.Entry, len(ms))
		tracks := make([]spotify.SavedTrack, len(ms))
		for i, m := range ms {
			byID[m.Track.ID], tracks[i] = m.Entry, m.Track
		}
		res, err := grouping.Build(tracks, infos, strat, opt)
		if err != nil {
			return nil, err
		}
		jobs := make([]zipJob, 0, len(res.Groups))
		for _, gr := range res.Groups {
			j := zipJob{Name: zipName(prefix, gr.Name)}
			for _, t := range gr.Tracks {
				j.Entries = append(j.Entries, byID[t.ID])
			}
			jobs = append(jobs, j)
		}
		return jobs, nil
	}, nil
}

type zipJob struct {
	Name    string
	Entries []download.Entry
}

func jobsBy(entries []download.Entry, name func(download.Entry) string) []zipJob {
	idx := map[string]int{}
	var jobs []zipJob
	for _, e := range entries {
		n := name(e)
		k := strings.ToLower(n)
		i, ok := idx[k]
		if !ok {
			i = len(jobs)
			idx[k] = i
			jobs = append(jobs, zipJob{Name: n})
		}
		jobs[i].Entries = append(jobs[i].Entries, e)
	}
	return jobs
}

func albumTitle(a download.Album) string {
	if a.Title == "" {
		return "Avulsas"
	}
	return a.Title
}

func zipName(parts ...string) string {
	parts = slices.DeleteFunc(parts, func(s string) bool { return strings.TrimSpace(s) == "" })
	return download.SafeName(strings.Join(parts, " - ")) + ".zip"
}

type downloadResult struct {
	Zips    []download.Report `json:"zips"`
	Missing []string          `json:"missing,omitempty"`
}

func saveZips(ctx context.Context, jobs []zipJob, d downloadFlags, ui playlistUI, out io.Writer) (*downloadResult, error) {
	res := &downloadResult{Zips: []download.Report{}}
	single := d.singleFile()
	if single && len(jobs) > 1 {
		return nil, fmt.Errorf("seriam %d ZIPs: em --out informe uma pasta, não um arquivo .zip", len(jobs))
	}
	paths := make([]string, len(jobs))
	total, size, unknown := 0, int64(0), false
	for i, j := range jobs {
		paths[i] = filepath.Join(d.out, j.Name)
		if single {
			paths[i] = d.out
		}
		if _, err := os.Stat(paths[i]); err == nil && !d.force {
			return nil, fmt.Errorf("%s já existe (use --force para sobrescrever ou --out para outro destino)", paths[i])
		}
		for _, e := range j.Entries {
			total++
			size += e.Track.Size
			unknown = unknown || e.Track.Size == 0
		}
	}
	for i, j := range jobs {
		fmt.Fprintf(out, "\n%s (%d faixas)\n", paths[i], len(j.Entries))
		for n, e := range j.Entries {
			if n == 30 {
				fmt.Fprintf(out, "  ... e mais %d\n", len(j.Entries)-n)
				break
			}
			fmt.Fprintf(out, "  %s: %s  [%s]\n", e.Track.Artist, e.Track.Title, e.Album.Source)
		}
	}
	about := ""
	switch {
	case size > 0 && unknown:
		about = ", pelo menos " + humanSize(size)
	case size > 0:
		about = ", " + humanSize(size)
	}
	fmt.Fprintln(out)
	if ok, err := ui.confirm(fmt.Sprintf("Baixar %d faixa(s) em %d ZIP(s)%s?", total, len(jobs), about)); err != nil {
		return nil, err
	} else if !ok {
		fmt.Fprintln(out, "Nada foi baixado.")
		return res, nil
	}

	progress := stderrProgress()
	var last error
	for i, j := range jobs {
		rep, err := download.WriteZip(ctx, paths[i], j.Entries, func(done, total int) { progress("Baixando", done, total) })
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			err = explainWriteError(paths[i], err)
			fmt.Fprintf(out, "Falhou: %s: %v\n", paths[i], err)
			last = err
			continue
		}
		res.Zips = append(res.Zips, rep)
		fmt.Fprintf(out, "Pronto: %s (%d faixas, %s)\n", rep.Path, rep.Tracks, humanSize(rep.Bytes))
		for _, f := range rep.Failed {
			fmt.Fprintf(out, "  ficou de fora: %s (%s)\n", f.Track, f.Error)
		}
	}
	if last != nil {
		return nil, fmt.Errorf("%d de %d ZIP(s) não foram gravados: %w", len(jobs)-len(res.Zips), len(jobs), last)
	}
	return res, nil
}

func stderrProgress() func(label string, done, total int) {
	tty := isTerminal(os.Stderr)
	return func(label string, done, total int) {
		if !tty {
			return
		}
		fmt.Fprintf(os.Stderr, "\r%s", progressBar(label, done, total))
		if done >= total {
			fmt.Fprintln(os.Stderr)
		}
	}
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KB", (n+1023)/1024)
}

func (m *menu) download() error {
	k, err := m.choose("Baixar músicas em ZIP (Internet Archive, Jamendo ou sua coleção)", []option{
		{"album", "Um álbum", "procura pelo nome ou link"},
		{"artist", "Um artista", "todos os álbuns disponíveis"},
		{"liked", "Minhas curtidas", "as que as fontes têm; divide por álbum, artista, gênero..."},
		{"search", "Só procurar", "lista álbuns sem baixar"},
	}, "1")
	if err != nil {
		return err
	}
	args := []string{"download", k}
	if k == "liked" {
		by, err := m.choose("Como dividir?", []option{
			{"all", "Um ZIP só", "com pastas por artista e álbum"},
			{"album", "Por álbum", "um ZIP por álbum"},
			{"artist", "Por artista", "um ZIP por artista"},
			{"macro-genre", "Por gênero", "Rock, Pop, MPB..."},
			{"decade", "Por década", "Anos 90, Anos 2000..."},
		}, "1")
		if err != nil {
			return err
		}
		args = append(args, "--zip-by="+by)
	} else {
		text, err := m.ask("Nome (ou link/referência do álbum)", "")
		if err != nil {
			return err
		}
		if text == "" {
			return nil
		}
		args = append(args, text)
		if k == "album" {
			args = append(args, "--pick")
		}
	}
	dir, err := m.ask("Pasta da sua coleção de música — Enter para usar só as fontes online", "")
	if err != nil {
		return err
	}
	if dir != "" {
		args = append(args, "--dir="+dir)
	}
	if k != "search" {
		dest, err := m.ask("Salvar em qual pasta", ".")
		if err != nil {
			return err
		}
		args = append(args, "--out="+dest)
	}
	fmt.Fprintf(m.out, "\n%s %s\n\n", m.paint("36", "▶"), m.paint("2", "likedsorter "+joinArgs(args)))
	if err := downloadWithUI(m.ctx, args[1:], m.out, func(io.Writer, bool) playlistUI { return m.ui() }); err != nil {
		fmt.Fprintln(m.out, m.paint("31", "erro: "+err.Error()))
	}
	m.pause()
	return nil
}
