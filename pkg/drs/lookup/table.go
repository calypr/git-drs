package lookup

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/calypr/git-drs/pkg/drs/record"
	"github.com/calypr/git-drs/pkg/drs/terra"
	"github.com/calypr/git-drs/pkg/git"
)

type Scope struct {
	Remote, Endpoint, Hub, Organization, Project, Prefix string
}

type snapshot struct {
	Scope     Scope
	Source    string
	Installed time.Time
	Pairs     map[string][]string
}

const (
	maxTableBytes = 64 << 20
	maxRowBytes   = 64 << 10
	maxRows       = 500000
)

func (s *Scope) path(ctx context.Context) (string, error) {
	for _, endpoint := range []*string{&s.Endpoint, &s.Hub} {
		if endpoint == &s.Hub && *endpoint == "" {
			continue
		}
		u, err := url.Parse(*endpoint)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
			return "", errors.New("invalid DRS lookup endpoint")
		}
		u.Host = strings.ToLower(u.Host)
		*endpoint = strings.TrimRight(u.String(), "/")
	}
	commonDir, err := git.ResolveGitCommonDir(ctx)
	if err != nil {
		return "", err
	}
	// A remote has one active snapshot. Check its full binding on every read.
	return tablePath(filepath.Join(commonDir, "drs"), s.Remote), nil
}

func tablePath(root, remote string) string {
	return filepath.Join(root, "lookup", fmt.Sprintf("%x.json", sha256.Sum256([]byte(remote))))
}

func hasInstalledTable(ctx context.Context, remote string) bool {
	if remote == "" {
		return false
	}
	commonDir, err := git.ResolveGitCommonDir(ctx)
	if err != nil {
		return false
	}
	_, err = os.Stat(tablePath(filepath.Join(commonDir, "drs"), remote))
	// Defer corrupt or inaccessible snapshots to the reader for diagnosis.
	return !errors.Is(err, os.ErrNotExist)
}

func (s Scope) identifier(raw string) (string, string, error) {
	uri, id, err := terra.NormalizeDRSURI(raw)
	if err != nil || strings.ContainsAny(raw, "?#@\t\r\n") || strings.Contains(raw, " ") || strings.IndexFunc(id, unicode.IsControl) >= 0 || id == "." || id == ".." {
		return "", "", errors.New("invalid DRS URI")
	}
	endpoint, err := url.Parse(s.Endpoint)
	if err != nil || endpoint.Hostname() == "" {
		return "", "", errors.New("invalid DRS endpoint")
	}
	authority, escaped, hosted := strings.Cut(strings.TrimPrefix(uri, "drs://"), "/")
	if hosted {
		if strings.Contains(escaped, "/") || !strings.EqualFold(authority, endpoint.Hostname()) {
			return "", "", errors.New("DRS authority outside remote")
		}
	} else {
		prefix, _, _ := strings.Cut(authority, ":")
		if s.Prefix == "" || !strings.EqualFold(prefix, s.Prefix) {
			return "", "", errors.New("untrusted compact DRS prefix")
		}
	}
	return uri, id, nil
}

func parseTable(ctx context.Context, scope Scope, r io.Reader) (map[string][]string, error) {
	limited := &io.LimitedReader{R: r, N: maxTableBytes + 1}
	lines := bufio.NewScanner(limited)
	lines.Buffer(nil, maxRowBytes)
	pairs := make(map[string][]string)
	seen := make(map[string]string)
	digestCol, uriCol, width := -1, -1, 0
	for n := 1; lines.Scan(); n++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if n > maxRows+1 || limited.N == 0 {
			return nil, errors.New("lookup table exceeds input limits")
		}
		reader := csv.NewReader(strings.NewReader(lines.Text()))
		reader.Comma = '\t'
		row, err := reader.Read()
		if err != nil || n > 1 && len(row) != width {
			return nil, fmt.Errorf("malformed TSV row %d", n)
		}
		if n == 1 {
			width = len(row)
			for i, col := range row {
				switch strings.TrimSpace(col) {
				case "sha256":
					if digestCol >= 0 {
						return nil, errors.New("duplicate sha256 column")
					}
					digestCol = i
				case "drs_uri":
					if uriCol >= 0 {
						return nil, errors.New("duplicate drs_uri column")
					}
					uriCol = i
				}
			}
			if digestCol < 0 || uriCol < 0 {
				return nil, errors.New("TSV requires sha256 and drs_uri columns")
			}
			continue
		}
		d, err := record.NormalizeSHA256(row[digestCol])
		if err != nil {
			return nil, fmt.Errorf("row %d: %w", n, err)
		}
		uri, id, err := scope.identifier(row[uriCol])
		if err != nil {
			return nil, fmt.Errorf("row %d: %w", n, err)
		}
		if old, ok := seen[id]; ok {
			if old != d {
				return nil, fmt.Errorf("row %d: conflicting SHA-256 for DRS identifier", n)
			}
			continue
		}
		seen[id] = d
		pairs[d] = append(pairs[d], uri)
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("read TSV (maximum row 64 KiB): %w", err)
	}
	if limited.N == 0 {
		return nil, errors.New("lookup table exceeds input limits")
	}
	if len(pairs) == 0 {
		return nil, errors.New("lookup table has no data rows")
	}
	return pairs, nil
}

func Install(ctx context.Context, s Scope, source string) error {
	path, err := s.path(ctx)
	if err != nil {
		return err
	}
	f, err := os.Open(source)
	if err != nil {
		return err
	}
	defer f.Close()
	pairs, err := parseTable(ctx, s, f)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("invalid lookup directory")
	}
	tmp, err := os.CreateTemp(dir, ".install-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	label := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, filepath.Base(source))
	err = json.NewEncoder(tmp).Encode(snapshot{Scope: s, Source: label, Installed: time.Now().UTC(), Pairs: pairs})
	if closeErr := tmp.Close(); err != nil {
		return err
	} else if closeErr != nil {
		return closeErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func loadTable(ctx context.Context, s Scope) (map[string][]string, error) {
	path, err := s.path(ctx)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 6*maxTableBytes {
		return nil, errors.New("invalid SHA-256 lookup table file")
	}
	var snap snapshot
	decoder := json.NewDecoder(io.LimitReader(f, 6*maxTableBytes))
	if decoder.Decode(&snap) != nil || decoder.Decode(new(any)) != io.EOF || len(snap.Pairs) == 0 || len(snap.Pairs) > maxRows || snap.Installed.IsZero() {
		return nil, errors.New("corrupt SHA-256 lookup table; reinstall it")
	}
	if snap.Scope != s {
		return nil, errors.New("SHA-256 lookup table scope changed; reinstall it for this remote")
	}
	return snap.Pairs, nil
}
