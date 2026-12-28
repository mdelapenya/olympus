package supervisor

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A reference supplies identifiers only. Construct every request from policy.
type investigation struct{ Head, Title, Description, Comment string }

var commentLink = regexp.MustCompile(`^https://github.com/([^/]+/[^/]+)/(issues|pull)/([1-9][0-9]*)#issuecomment-([1-9][0-9]*)$`)
var investigateVerb = regexp.MustCompile(`(?i)\b(investigate|investigation|trace|inspect|investiga|investigar)\b`)

func (s service) investigate(ctx context.Context, branch string, m message) (investigation, error) {
	var result investigation
	if branch == "" || s.Role != "engineer" || !(mentionConfig{}).allowed(s.Policy, m.User) {
		return result, nil
	}
	if !name.MatchString(branch) || strings.Contains(branch, "..") {
		return result, invalid
	}
	var link string
	for _, word := range strings.Fields(m.Text) {
		ref, _, _ := strings.Cut(strings.Trim(word, "<>"), "|")
		if strings.HasPrefix(ref, "https://github.com/") {
			if link != "" {
				return result, nil
			}
			link = ref
		}
	}
	if link == "" && !investigateVerb.MatchString(m.Text) {
		return result, nil
	}
	if link != "" && (!strings.HasPrefix(link, "https://github.com/"+s.Repo+"/") || !commentLink.MatchString(link) || strings.Contains(m.Text, "Please discuss the proposed plan on GitHub")) {
		return result, nil
	}
	if err := s.githubIdentity(ctx); err != nil {
		return result, err
	}
	if link != "" {
		match := commentLink.FindStringSubmatch(link)
		if match == nil || match[1] != s.Repo {
			return result, nil
		}
		number, err := strconv.Atoi(match[3])
		if err != nil {
			return result, changed
		}
		id, err := strconv.ParseInt(match[4], 10, 64)
		if err != nil {
			return result, changed
		}
		path := fmt.Sprintf("%s/issues/%d", s.repoURL(), number)
		var item issue
		if err = s.api(ctx, s.github, path, nil, &item); err != nil {
			return result, err
		}
		if item.Number != number || (len(item.Pull) > 0) != (match[2] == "pull") {
			return result, changed
		}
		result.Title, result.Description = item.Title, item.Body
		comments, err := pages[feedback](ctx, s, path+"/comments")
		if err != nil {
			return result, err
		}
		for _, c := range comments {
			if c.ID == id && c.URL == link {
				result.Comment = c.Body
				break
			}
		}
		if strings.TrimSpace(result.Comment) == "" {
			return result, changed
		}
	}
	text := result.Title + result.Description + result.Comment
	if len(text) > 64000 || sensitive.MatchString(text) {
		return result, changed
	}
	var ref struct{ Object struct{ SHA string } }
	if err := s.api(ctx, s.github, s.repoURL()+"/git/ref/heads/"+branch, nil, &ref); err != nil {
		return result, err
	}
	if !sha.MatchString(ref.Object.SHA) {
		return result, unavailable
	}
	result.Head = ref.Object.SHA
	return result, nil
}

var sourcePath = regexp.MustCompile(`^(?:[a-zA-Z0-9_][a-zA-Z0-9_.-]*/)*[a-zA-Z0-9_][a-zA-Z0-9_.-]*\.(?:go|java|kt|kts|swift|m?js|jsx|tsx?|rs|py|rb|c|cpp|h|sql|vue|dart)$`)
var citation = regexp.MustCompile(`(?:^|[[:space:](\x60])(?:source/)?([a-zA-Z0-9_./-]+):([1-9][0-9]*)\b`)

// Read regular blobs by object ID. Never check out project settings, symlinks,
// submodules, build hooks or repository-supplied runtime configuration.
func sourceSnapshot(ctx context.Context, dir, run, head string) (map[string]int, error) {
	tree := guestGit(ctx, dir, "ls-tree", "-rz", head)
	out := capped{limit: 8 << 20}
	tree.Stdout = &out
	if tree.Run() != nil {
		return nil, failed
	}
	var paths []string
	var input bytes.Buffer
	for _, entry := range bytes.Split(out.Bytes(), []byte{0}) {
		meta, path, ok := strings.Cut(string(entry), "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[0] != "100644" && fields[0] != "100755" || fields[1] != "blob" || !sha.MatchString(fields[2]) || !sourcePath.MatchString(path) {
			continue
		}
		paths = append(paths, path)
		fmt.Fprintln(&input, fields[2])
	}
	if len(paths) == 0 || len(paths) > 25000 {
		return nil, failed
	}
	cmd := guestGit(ctx, dir, "cat-file", "--batch")
	cmd.Stdin = &input
	pipe, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil, failed
	}
	defer func() {
		if cmd.ProcessState == nil {
			pipe.Close()
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	r := bufio.NewReader(io.LimitReader(pipe, 128<<20))
	lines := map[string]int{}
	for _, path := range paths {
		header, err := r.ReadString('\n')
		fields := strings.Fields(header)
		if err != nil || len(fields) != 3 || fields[1] != "blob" {
			return nil, failed
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 {
			return nil, failed
		}
		if size > 512<<10 {
			if _, err := io.CopyN(io.Discard, r, int64(size)+1); err != nil {
				return nil, failed
			}
			continue
		}
		data := make([]byte, size+1)
		if _, err := io.ReadFull(r, data); err != nil || data[size] != '\n' {
			return nil, failed
		}
		data = data[:size]
		if len(data) == 0 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 || sensitive.Match(data) {
			continue
		}
		dst := filepath.Join(run, "source", path)
		if os.MkdirAll(filepath.Dir(dst), 0700) != nil {
			return nil, failed
		}
		file, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
		if err != nil {
			return nil, failed
		}
		_, err = file.Write(data)
		if file.Close() != nil || err != nil {
			return nil, failed
		}
		lines[path] = 1 + bytes.Count(bytes.TrimSuffix(data, []byte{'\n'}), []byte{'\n'})
	}
	if cmd.Wait() != nil || len(lines) == 0 {
		return nil, failed
	}
	return lines, nil
}
func citedSource(body string, lines map[string]int) bool {
	for _, m := range citation.FindAllStringSubmatch(body, -1) {
		if n, err := strconv.Atoi(m[2]); err == nil && n <= lines[m[1]] {
			return true
		}
	}
	return false
}
