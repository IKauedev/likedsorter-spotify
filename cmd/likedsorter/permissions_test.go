package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ikauedeveloper/likedsorter/internal/testutil"
)

type scriptedUI struct {
	answers []string
	asked   int
}

func (s *scriptedUI) ui(io.Writer, bool) playlistUI {
	u := yesUI(true)
	u.ask = func(string) (string, error) {
		if s.asked >= len(s.answers) {
			return "", io.EOF
		}
		s.asked++
		return s.answers[s.asked-1], nil
	}
	return u
}

func TestDownloadAsksPermission(t *testing.T) {
	t.Setenv("LIKEDSORTER_CONFIG_DIR", testutil.TempDir(t))
	root, dest, other := musicFolder(t), testutil.TempDir(t), testutil.TempDir(t)
	album := func(answer, out string, extra ...string) (int, string, error) {
		s := &scriptedUI{answers: strings.Fields(answer)}
		var text bytes.Buffer
		args := append([]string{"album", "local:Djavan/Luz", "--dir", root, "--out", out, "--force"}, extra...)
		err := downloadWithUI(context.Background(), args, &text, s.ui)
		return s.asked, text.String(), err
	}

	_, text, err := album("n", dest)
	if !errors.Is(err, errPermissionDenied) || zipNames(t, dest) != "" {
		t.Fatalf("não: err=%v arquivos=%q", err, zipNames(t, dest))
	}
	if !strings.Contains(text, "ler as músicas da pasta "+root) || !strings.Contains(text, "gravar arquivos ZIP na pasta "+dest) || strings.Contains(text, "archive.org") {
		t.Errorf("deveria listar só o que será usado:\n%s", text)
	}
	if n, _, err := album("talvez s", dest); err != nil || n != 2 || zipNames(t, dest) != "Djavan - Luz.zip" {
		t.Errorf("só desta vez: perguntas=%d err=%v", n, err)
	}
	if n, _, err := album("t", dest); err != nil || n != 1 {
		t.Errorf("sempre: perguntas=%d err=%v", n, err)
	}
	if n, _, err := album("", filepath.Join(dest, "sub")); err != nil || n != 0 {
		t.Errorf("subpasta já liberada perguntou %d vez(es): %v", n, err)
	}
	n, text, err := album("n", other)
	if n != 1 || !errors.Is(err, errPermissionDenied) || strings.Contains(text, root) || !strings.Contains(text, other) {
		t.Errorf("pasta nova deveria perguntar só por ela: n=%d err=%v\n%s", n, err, text)
	}
	if n, _, err := album("", other, "--yes"); err != nil || n != 0 {
		t.Errorf("--yes: perguntas=%d err=%v", n, err)
	}
	if n, _, _ := album("n", other); n != 1 {
		t.Error("--yes não pode salvar a permissão")
	}
}

func TestSearchAsksOnlyForSites(t *testing.T) {
	t.Setenv("LIKEDSORTER_CONFIG_DIR", testutil.TempDir(t))
	t.Setenv("JAMENDO_CLIENT_ID", "abc")
	s := &scriptedUI{answers: []string{"n"}}
	var text bytes.Buffer
	err := downloadWithUI(context.Background(), []string{"search", "x"}, &text, s.ui)
	if !errors.Is(err, errPermissionDenied) || s.asked != 1 {
		t.Fatalf("err=%v perguntas=%d", err, s.asked)
	}
	if err := downloadWithUI(context.Background(), []string{"search", "x"}, io.Discard, s.ui); !errors.Is(err, errPermissionNeeded) {
		t.Errorf("sem resposta possível: %v", err)
	}
	if out := text.String(); !strings.Contains(out, "archive.org") || !strings.Contains(out, "jamendo.com") || strings.Contains(out, "pasta") {
		t.Errorf("pedido:\n%s", out)
	}
}

func TestPermissionsCommand(t *testing.T) {
	cfg := testutil.TempDir(t)
	t.Setenv("LIKEDSORTER_CONFIG_DIR", cfg)
	t.Setenv("JAMENDO_CLIENT_ID", "")
	root, dest := musicFolder(t), testutil.TempDir(t)
	cmd := func(args ...string) (permissions, error) {
		var out bytes.Buffer
		if err := runDownload(context.Background(), append(append([]string{"permissions"}, args...), "--json"), &out); err != nil {
			return permissions{}, err
		}
		var p permissions
		if err := json.Unmarshal(out.Bytes(), &p); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		return p, nil
	}
	for range 2 {
		p, err := cmd("allow", "--dir", root, "--out", dest)
		if err != nil || len(p.Sites) != 1 || len(p.Read) != 1 || len(p.Write) != 1 {
			t.Fatalf("allow: %+v %v", p, err)
		}
	}
	s := &scriptedUI{}
	if err := downloadWithUI(context.Background(), []string{"album", "local:Djavan/Luz", "--dir", root, "--out", dest}, io.Discard, s.ui); err != nil || s.asked != 0 {
		t.Errorf("liberado antes: perguntas=%d err=%v", s.asked, err)
	}
	if p, err := cmd("revoke"); err != nil || !p.empty() {
		t.Errorf("revoke: %+v %v", p, err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "permissions.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cmd("list"); err == nil || !strings.Contains(err.Error(), "revoke") {
		t.Errorf("arquivo corrompido: %v", err)
	}
	if _, err := cmd("revoke"); err != nil {
		t.Errorf("revoke precisa funcionar com o arquivo corrompido: %v", err)
	}
	if _, err := cmd("outra"); err == nil {
		t.Error("ação desconhecida deveria falhar")
	}
}

func TestInsideAny(t *testing.T) {
	base := filepath.Join(testutil.TempDir(t), "Musicas")
	for target, want := range map[string]bool{
		base: true, filepath.Join(base, "a", "b"): true, base + "2": false, filepath.Dir(base): false, filepath.Join(base, "..", "Outra"): false,
	} {
		if insideAny([]string{base}, target) != want {
			t.Errorf("insideAny(%q) != %v", target, want)
		}
	}
}

func TestExplainWriteError(t *testing.T) {
	denied := &fs.PathError{Op: "open", Path: "x", Err: fs.ErrPermission}
	if err := explainWriteError(filepath.Join("pasta", "a.zip"), denied); !strings.Contains(err.Error(), "--out") || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("%v", err)
	}
	if err := explainWriteError("a.zip", io.EOF); !errors.Is(err, io.EOF) || strings.Contains(err.Error(), "--out") {
		t.Errorf("outros erros não mudam: %v", err)
	}
}
