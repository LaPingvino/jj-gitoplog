// jj-gitoplog: backup and restore JJ operation log via Git refs.
// Stores .jj/repo/op_store/ and .jj/repo/store/extra/ as a tar.gz blob
// under refs/jj/oplog on any standard Git remote.
//
// Usage:
//
//	jj-gitoplog push [--remote origin] [--ref refs/jj/oplog] [--keep-refs] [path]
//	jj-gitoplog pull [--remote origin] [--ref refs/jj/oplog] [--force] [path]
//	jj-gitoplog status [--remote origin] [--ref refs/jj/oplog] [path]
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// findJJRoot walks up from start looking for a directory containing .jj/
func findJJRoot(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".jj")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no .jj/ directory found (walked up from %s)", start)
		}
		dir = parent
	}
}

// findGitDir reads .jj/repo/store/git_target and resolves the git dir path.
// In colocated repos the target is a relative path like "../../../.git".
// In non-colocated repos it is "git" (meaning .jj/repo/store/git/).
func findGitDir(jjRoot string) (string, error) {
	targetFile := filepath.Join(jjRoot, ".jj", "repo", "store", "git_target")
	data, err := os.ReadFile(targetFile)
	if err != nil {
		return "", fmt.Errorf("reading git_target: %w", err)
	}
	target := strings.TrimSpace(string(data))
	// Resolve relative to the directory containing git_target
	base := filepath.Join(jjRoot, ".jj", "repo", "store")
	gitDir := filepath.Join(base, target)
	gitDir, err = filepath.EvalSymlinks(filepath.Clean(gitDir))
	if err != nil {
		// EvalSymlinks fails if path doesn't exist yet; use Clean only
		gitDir = filepath.Clean(filepath.Join(base, target))
	}
	return gitDir, nil
}

// archiveMeta creates a tar.gz of op_store/ and store/extra/ relative to
// <jjRoot>/.jj/repo/ so that extraction can be done directly into that dir.
func archiveMeta(jjRoot string) ([]byte, error) {
	repoDir := filepath.Join(jjRoot, ".jj", "repo")

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	dirs := []string{
		filepath.Join(repoDir, "op_store"),
		filepath.Join(repoDir, "store", "extra"),
	}

	for _, dir := range dirs {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			// skip missing directories gracefully
			continue
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			// Compute archive path relative to repoDir
			rel, err := filepath.Rel(repoDir, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)

			info, err := d.Info()
			if err != nil {
				return err
			}

			hdr := &tar.Header{
				Name:    rel,
				ModTime: info.ModTime(),
			}

			if d.IsDir() {
				hdr.Typeflag = tar.TypeDir
				hdr.Mode = 0o755
				return tw.WriteHeader(hdr)
			}

			hdr.Typeflag = tar.TypeReg
			hdr.Mode = int64(info.Mode())
			hdr.Size = info.Size()

			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}

			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(tw, f)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("walking %s: %w", dir, err)
		}
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// gitRun executes a git command with --git-dir set and returns trimmed stdout.
func gitRun(gitDir string, args ...string) (string, error) {
	allArgs := append([]string{"--git-dir=" + gitDir}, args...)
	cmd := exec.Command("git", allArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

// cmdPush archives op_store + store/extra and pushes as a Git blob/tree/commit
// to <remote> <ref>.
func cmdPush(jjRoot, gitDir, remote, ref string, keepRefs bool) error {
	fmt.Printf("Archiving JJ metadata from %s ...\n", jjRoot)
	data, err := archiveMeta(jjRoot)
	if err != nil {
		return fmt.Errorf("archive: %w", err)
	}
	fmt.Printf("Archive size: %d bytes\n", len(data))

	// git hash-object -w --stdin
	cmd := exec.Command("git", "--git-dir="+gitDir, "hash-object", "-w", "--stdin")
	cmd.Stdin = bytes.NewReader(data)
	var hout, herr bytes.Buffer
	cmd.Stdout = &hout
	cmd.Stderr = &herr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("hash-object: %w\n%s", err, herr.String())
	}
	blobSHA := strings.TrimSpace(hout.String())
	fmt.Printf("Blob SHA: %s\n", blobSHA)

	// git mktree: "100644 blob <sha> jj-oplog.tar.gz\n"
	treeInput := fmt.Sprintf("100644 blob %s\tjj-oplog.tar.gz\n", blobSHA)
	cmd2 := exec.Command("git", "--git-dir="+gitDir, "mktree")
	cmd2.Stdin = strings.NewReader(treeInput)
	var tout, terr bytes.Buffer
	cmd2.Stdout = &tout
	cmd2.Stderr = &terr
	if err := cmd2.Run(); err != nil {
		return fmt.Errorf("mktree: %w\n%s", err, terr.String())
	}
	treeSHA := strings.TrimSpace(tout.String())

	// git commit-tree (orphan commit — no -p)
	msg := fmt.Sprintf("jj oplog %s", time.Now().UTC().Format(time.RFC3339))
	commitSHA, err := gitRun(gitDir, "commit-tree", "-m", msg, treeSHA)
	if err != nil {
		return fmt.Errorf("commit-tree: %w", err)
	}
	fmt.Printf("Commit SHA: %s\n", commitSHA)

	// git push --force <remote> <commit>:<ref>
	fmt.Printf("Pushing to %s %s ...\n", remote, ref)
	refspec := commitSHA + ":" + ref
	_, err = gitRun(gitDir, "push", "--force", remote, refspec)
	if err != nil {
		return fmt.Errorf("push: %w", err)
	}
	fmt.Printf("Done. commit=%s\n", commitSHA)

	if keepRefs {
		fmt.Println("Pushing keep refs...")
		_, err = gitRun(gitDir, "push", "--force", remote, "refs/jj/keep/*:refs/jj/keep/*")
		if err != nil {
			// Non-fatal: keep refs may not exist
			fmt.Printf("Warning: keep refs push failed (may be empty): %v\n", err)
		}
	}
	return nil
}

// cmdPull fetches the ref and extracts the tar.gz into <jjRoot>/.jj/repo/.
func cmdPull(jjRoot, gitDir, remote, ref string, force bool) error {
	repoDir := filepath.Join(jjRoot, ".jj", "repo")

	// Check existing dirs
	opStore := filepath.Join(repoDir, "op_store")
	extraDir := filepath.Join(repoDir, "store", "extra")
	for _, d := range []string{opStore, extraDir} {
		if _, err := os.Stat(d); err == nil && !force {
			return fmt.Errorf("%s already exists; use --force to overwrite", d)
		}
	}

	// git fetch <remote> <ref>:<ref>
	fmt.Printf("Fetching %s from %s ...\n", ref, remote)
	_, err := gitRun(gitDir, "fetch", remote, ref+":"+ref)
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}

	// git rev-parse <ref>:jj-oplog.tar.gz → blob SHA
	blobSHA, err := gitRun(gitDir, "rev-parse", ref+":jj-oplog.tar.gz")
	if err != nil {
		return fmt.Errorf("rev-parse blob: %w", err)
	}
	fmt.Printf("Blob SHA: %s\n", blobSHA)

	// git cat-file blob <sha>
	cmd := exec.Command("git", "--git-dir="+gitDir, "cat-file", "blob", blobSHA)
	var cout, cerr bytes.Buffer
	cmd.Stdout = &cout
	cmd.Stderr = &cerr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("cat-file: %w\n%s", err, cerr.String())
	}

	fmt.Printf("Extracting %d bytes to %s ...\n", cout.Len(), repoDir)
	if err := extractTarGz(cout.Bytes(), repoDir); err != nil {
		return fmt.Errorf("extract: %w", err)
	}
	fmt.Println("Done. Run `jj op log` to verify.")
	return nil
}

// extractTarGz unpacks data into destDir, creating directories as needed.
func extractTarGz(data []byte, destDir string) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		target := filepath.Join(destDir, filepath.FromSlash(hdr.Name))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fs.FileMode(hdr.Mode))
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			f.Close()
		}
	}
	return nil
}

// cmdStatus fetches the ref and shows commit timestamp + blob size.
func cmdStatus(jjRoot, gitDir, remote, ref string) error {
	fmt.Printf("Fetching %s from %s ...\n", ref, remote)
	_, err := gitRun(gitDir, "fetch", remote, ref+":"+ref)
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}

	commitSHA, err := gitRun(gitDir, "rev-parse", ref)
	if err != nil {
		return fmt.Errorf("rev-parse ref: %w", err)
	}

	// Show commit message (which contains timestamp)
	msg, err := gitRun(gitDir, "log", "-1", "--pretty=%s", commitSHA)
	if err != nil {
		return fmt.Errorf("log: %w", err)
	}

	// Get blob size
	blobSHA, err := gitRun(gitDir, "rev-parse", ref+":jj-oplog.tar.gz")
	if err != nil {
		return fmt.Errorf("rev-parse blob: %w", err)
	}
	sizeStr, err := gitRun(gitDir, "cat-file", "-s", blobSHA)
	if err != nil {
		return fmt.Errorf("cat-file -s: %w", err)
	}

	fmt.Printf("Remote ref: %s\n", ref)
	fmt.Printf("Commit:     %s\n", commitSHA)
	fmt.Printf("Message:    %s\n", msg)
	fmt.Printf("Blob size:  %s bytes\n", sizeStr)
	return nil
}

func usage() {
	fmt.Fprintf(os.Stderr, `jj-gitoplog: backup/restore JJ operation log via Git refs

Usage:
  jj-gitoplog push   [--remote <r>] [--ref <ref>] [--keep-refs] [path]
  jj-gitoplog pull   [--remote <r>] [--ref <ref>] [--force] [path]
  jj-gitoplog status [--remote <r>] [--ref <ref>] [path]

Defaults: remote=origin, ref=refs/jj/oplog, path=current directory.

Backs up: .jj/repo/op_store/ and .jj/repo/store/extra/
`)
	os.Exit(1)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}

	subcmd := os.Args[1]
	args := os.Args[2:]

	fs := flag.NewFlagSet(subcmd, flag.ExitOnError)
	remote := fs.String("remote", "origin", "Git remote name")
	ref := fs.String("ref", "refs/jj/oplog", "Git ref to use")
	keepRefs := fs.Bool("keep-refs", false, "Also push refs/jj/keep/* (push only)")
	force := fs.Bool("force", false, "Overwrite existing op_store/extra dirs (pull only)")

	if err := fs.Parse(args); err != nil {
		usage()
	}

	startPath := "."
	if fs.NArg() > 0 {
		startPath = fs.Arg(0)
	}

	jjRoot, err := findJJRoot(startPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	gitDir, err := findGitDir(jjRoot)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("JJ root: %s\n", jjRoot)
	fmt.Printf("Git dir: %s\n", gitDir)

	switch subcmd {
	case "push":
		err = cmdPush(jjRoot, gitDir, *remote, *ref, *keepRefs)
	case "pull":
		err = cmdPull(jjRoot, gitDir, *remote, *ref, *force)
	case "status":
		err = cmdStatus(jjRoot, gitDir, *remote, *ref)
	default:
		usage()
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
