package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ikauedeveloper/likedsorter/internal/config"
	"github.com/ikauedeveloper/likedsorter/internal/download"
	"github.com/ikauedeveloper/likedsorter/internal/fsutil"
)

var (
	errPermissionDenied = errors.New("permissão negada; nada foi acessado nem gravado")
	errPermissionNeeded = errors.New("permissão necessária: rode em um terminal, passe --yes ou libere antes com `likedsorter download permissions allow`")
)

var sourceSites = map[string]string{
	download.SourceArchive: "archive.org",
	download.SourceJamendo: "jamendo.com",
}

type permissions struct {
	Sites []string `json:"sites"`
	Read  []string `json:"read"`
	Write []string `json:"write"`
}

func (p permissions) empty() bool { return len(p.Sites)+len(p.Read)+len(p.Write) == 0 }

func (p permissions) missing(granted permissions) permissions {
	uncovered := func(want, have []string) []string {
		return slices.DeleteFunc(slices.Clone(want), func(dir string) bool { return insideAny(have, dir) })
	}
	return permissions{
		Sites: slices.DeleteFunc(slices.Clone(p.Sites), func(s string) bool { return slices.Contains(granted.Sites, s) }),
		Read:  uncovered(p.Read, granted.Read),
		Write: uncovered(p.Write, granted.Write),
	}
}

func (p permissions) lines() []string {
	var out []string
	for _, s := range p.Sites {
		out = append(out, "acessar o site "+s)
	}
	for _, d := range p.Read {
		out = append(out, "ler as músicas da pasta "+d)
	}
	for _, d := range p.Write {
		out = append(out, "gravar arquivos ZIP na pasta "+d)
	}
	return out
}

func insideAny(dirs []string, target string) bool {
	return slices.ContainsFunc(dirs, func(d string) bool {
		rel, err := filepath.Rel(d, target)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	})
}

func permissionsPath() (string, error) {
	dir, err := config.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "permissions.json"), nil
}

func loadPermissions() (permissions, error) {
	p := permissions{Sites: []string{}, Read: []string{}, Write: []string{}}
	path, err := permissionsPath()
	if err != nil {
		return p, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, fmt.Errorf("%s está corrompido (rode `likedsorter download permissions revoke` para recomeçar): %w", path, err)
	}
	return p, nil
}

func grantPermissions(granted, extra permissions) error {
	path, err := permissionsPath()
	if err != nil {
		return err
	}
	granted.Sites = append(granted.Sites, extra.Sites...)
	granted.Read = append(granted.Read, extra.Read...)
	granted.Write = append(granted.Write, extra.Write...)
	b, err := json.MarshalIndent(granted, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, append(b, '\n'))
}

func (d *downloadFlags) needs(ps []download.Provider, write bool) (permissions, error) {
	var p permissions
	for _, src := range ps {
		if site := sourceSites[src.Name()]; site != "" && !slices.Contains(p.Sites, site) {
			p.Sites = append(p.Sites, site)
		}
		if src.Name() != download.SourceLocal || len(p.Read) > 0 {
			continue
		}
		for _, dir := range d.dirs() {
			abs, err := filepath.Abs(dir)
			if err != nil {
				return p, err
			}
			p.Read = append(p.Read, abs)
		}
	}
	if write {
		dir := d.out
		if d.singleFile() {
			dir = filepath.Dir(dir)
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			return p, err
		}
		p.Write = []string{abs}
	}
	return p, nil
}

func (d *downloadFlags) requestAccess(ps []download.Provider, write bool, ui playlistUI, out io.Writer) error {
	if d.yes {
		return nil
	}
	need, err := d.needs(ps, write)
	if err != nil {
		return err
	}
	granted, err := loadPermissions()
	if err != nil {
		return err
	}
	need = need.missing(granted)
	if need.empty() {
		return nil
	}
	fmt.Fprintln(out, "O likedsorter precisa da sua permissão para:")
	for _, l := range need.lines() {
		fmt.Fprintln(out, "  - "+l)
	}
	for {
		answer, err := ui.ask("Permitir? (s = só desta vez, t = sempre, n = não) [n]")
		if errors.Is(err, io.EOF) {
			return errPermissionNeeded
		}
		if err != nil {
			return err
		}
		switch strings.ToLower(answer) {
		case "s", "sim", "y", "yes":
			return nil
		case "t", "sempre":
			if err := grantPermissions(granted, need); err != nil {
				return err
			}
			fmt.Fprintln(out, "Permissão salva. Para ver ou revogar: likedsorter download permissions")
			return nil
		case "", "n", "não", "nao", "no":
			return errPermissionDenied
		}
		fmt.Fprintln(out, "Responda s, t ou n.")
	}
}

func downloadPermissions(_ context.Context, args []string, out io.Writer, _ func(io.Writer, bool) playlistUI) (any, error) {
	fl := flag.NewFlagSet("download permissions", flag.ContinueOnError)
	var d downloadFlags
	d.register(fl)
	d.registerZip(fl)
	pos, err := parseMixed(fl, args)
	if err != nil {
		return nil, err
	}
	action := strings.Join(pos, " ")
	switch action {
	case "", "list":
	case "allow":
		ps, err := d.providers()
		if err != nil {
			return nil, err
		}
		need, err := d.needs(ps, true)
		if err != nil {
			return nil, err
		}
		granted, err := loadPermissions()
		if err != nil {
			return nil, err
		}
		if err := grantPermissions(granted, need.missing(granted)); err != nil {
			return nil, err
		}
	case "revoke":
		path, err := permissionsPath()
		if err != nil {
			return nil, err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("ação %q desconhecida (use list, allow ou revoke)", action)
	}
	p, err := loadPermissions()
	if err != nil {
		return nil, err
	}
	if p.empty() {
		fmt.Fprintln(out, "Nenhuma permissão salva: o download pergunta antes de cada uso.")
		return p, nil
	}
	fmt.Fprintln(out, "O download pode, sem perguntar:")
	for _, l := range p.lines() {
		fmt.Fprintln(out, "  - "+l)
	}
	fmt.Fprintln(out, "Para revogar tudo: likedsorter download permissions revoke")
	return p, nil
}

func explainWriteError(path string, err error) error {
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	return fmt.Errorf("o sistema não permite gravar em %s; escolha outra pasta com --out: %w", filepath.Dir(path), err)
}

func (m *menu) permissionsMenu() error {
	m.exec("download", "permissions")
	revoke, err := m.confirm("Revogar todas as permissões salvas?", false)
	if err != nil {
		return err
	}
	if revoke {
		m.exec("download", "permissions", "revoke")
		m.pause()
	}
	return nil
}
