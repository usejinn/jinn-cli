package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	jinn "usejinn.com/go"
)

func resolveRemotePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "." {
		return "/workspace"
	}
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	return path.Clean("/workspace/" + p)
}

func openFilesClient(ctx context.Context, c *jinn.Client, target, user string) (*jinn.FilesClient, error) {
	req := jinn.FilesRequest{User: user}
	if jinnRun(target) {
		return c.RunFiles(ctx, target, req)
	}
	return c.MachineFiles(ctx, target, req)
}

func closeFilesClient(fc *jinn.FilesClient) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = fc.Close(ctx)
}

// filesCmd provides direct SFTP-backed file access on active runs and running machines:
//
//	jinn files [ls] TARGET [PATH] [--user USER]
//	jinn files cat TARGET PATH [--user USER]
//	jinn files get TARGET PATH… [--to DIR] [--user USER]
//	jinn files put TARGET FILE… [--to DIR] [--overwrite] [--user USER]
func filesCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageError("usage: jinn files ls|cat|get|put TARGET …")
	}
	switch args[0] {
	case "ls":
		return filesListCmd(ctx, args[1:])
	case "cat":
		return filesCatCmd(ctx, args[1:])
	case "get":
		return filesGetCmd(ctx, args[1:])
	case "put":
		return filesPutCmd(ctx, args[1:])
	default:
		return filesListCmd(ctx, args)
	}
}

// parseTargetFlags lets callers pass flags before or after positional arguments.
func parseTargetFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos, flags []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			if !strings.Contains(a, "=") {
				name := strings.TrimLeft(a, "-")
				if f := fs.Lookup(name); f != nil {
					if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
						if i+1 < len(args) {
							i++
							flags = append(flags, args[i])
						}
					}
				}
			}
		} else {
			pos = append(pos, a)
		}
	}
	if err := fs.Parse(flags); err != nil {
		return nil, usageError(err.Error())
	}
	pos = append(pos, fs.Args()...)
	return pos, nil
}

func filesListCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("files ls", flag.ContinueOnError)
	user := fs.String("user", "", "Linux user inside the VM (default jinn)")
	pos, err := parseTargetFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 {
		return usageError("usage: jinn files [ls] TARGET [PATH] [--user USER]")
	}
	c, err := client()
	if err != nil {
		return err
	}
	fc, err := openFilesClient(ctx, c, pos[0], *user)
	if err != nil {
		return err
	}
	defer closeFilesClient(fc)
	dir := "/workspace"
	if len(pos) == 2 {
		dir = resolveRemotePath(pos[1])
	}
	entries, err := fc.ListAll(ctx, dir)
	if err != nil {
		return err
	}
	if asJSON {
		emit(entries)
		return nil
	}
	for _, e := range entries {
		switch e.Type {
		case "directory":
			fmt.Printf("%-40s %s\n", e.Name+"/", paint(dim, "dir"))
		case "symlink":
			fmt.Printf("%-40s -> %s\n", e.Name, e.Target)
		default:
			fmt.Printf("%-40s %9s\n", e.Name, size(e.Size))
		}
	}
	return nil
}

func filesCatCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("files cat", flag.ContinueOnError)
	user := fs.String("user", "", "Linux user inside the VM (default jinn)")
	pos, err := parseTargetFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usageError("usage: jinn files cat TARGET PATH [--user USER]")
	}
	c, err := client()
	if err != nil {
		return err
	}
	fc, err := openFilesClient(ctx, c, pos[0], *user)
	if err != nil {
		return err
	}
	defer closeFilesClient(fc)
	rc, err := fc.Read(ctx, resolveRemotePath(pos[1]), 0, 0)
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(os.Stdout, rc)
	return err
}

func filesGetCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("files get", flag.ContinueOnError)
	user := fs.String("user", "", "Linux user inside the VM (default jinn)")
	to := fs.String("to", ".", "local destination directory")
	pos, err := parseTargetFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return usageError("usage: jinn files get TARGET PATH… [--to DIR] [--user USER]")
	}
	c, err := client()
	if err != nil {
		return err
	}
	fc, err := openFilesClient(ctx, c, pos[0], *user)
	if err != nil {
		return err
	}
	defer closeFilesClient(fc)
	var got []string
	for _, raw := range pos[1:] {
		remotePath := resolveRemotePath(raw)
		base := path.Base(remotePath)
		if !filepath.IsLocal(base) {
			return fmt.Errorf("unexpected file name %q", raw)
		}
		target := filepath.Join(*to, base)
		if err := downloadRemoteFile(ctx, fc, remotePath, target); err != nil {
			return err
		}
		got = append(got, target)
	}
	if asJSON {
		emit(map[string]any{"files": got, "to": *to})
		return nil
	}
	for _, p := range got {
		fmt.Println(p)
	}
	return nil
}

func filesPutCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("files put", flag.ContinueOnError)
	user := fs.String("user", "", "Linux user inside the VM (default jinn)")
	to := fs.String("to", "/workspace", "remote destination directory")
	overwrite := fs.Bool("overwrite", false, "replace existing files atomically")
	pos, err := parseTargetFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return usageError("usage: jinn files put TARGET FILE… [--to DIR] [--overwrite] [--user USER]")
	}
	c, err := client()
	if err != nil {
		return err
	}
	fc, err := openFilesClient(ctx, c, pos[0], *user)
	if err != nil {
		return err
	}
	defer closeFilesClient(fc)
	dir := resolveRemotePath(*to)
	var uploaded []string
	for _, localPath := range pos[1:] {
		remotePath := path.Join(dir, filepath.Base(localPath))
		if err := uploadLocalFile(ctx, fc, localPath, remotePath, *overwrite); err != nil {
			return err
		}
		uploaded = append(uploaded, remotePath)
	}
	if asJSON {
		emit(map[string]any{"files": uploaded, "dir": dir})
		return nil
	}
	for _, p := range uploaded {
		fmt.Printf("%s %s\n", paint(green, "→"), p)
	}
	return nil
}

func downloadRemoteFile(ctx context.Context, fc *jinn.FilesClient, remotePath, localPath string) error {
	rc, err := fc.Read(ctx, remotePath, 0, 0)
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return err
	}
	dst, err := os.Create(localPath)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, rc)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	return err
}

func uploadLocalFile(ctx context.Context, fc *jinn.FilesClient, localPath, remotePath string, overwrite bool) error {
	info, err := os.Stat(localPath)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errors.New(localPath + " is a folder: copy individual files or send a .tar.gz")
	}
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	return fc.Write(ctx, remotePath, f, info.Size(), overwrite)
}

// splitRemote splits TARGET:PATH for runs (run_…:path) or machines (slug|mch_…|name:path).
func splitRemote(arg string) (target, remotePath string, ok bool) {
	target, remotePath, ok = strings.Cut(arg, ":")
	if !ok || target == "" || remotePath == "" {
		return "", "", false
	}
	// Avoid misinterpreting a Windows drive path like C:\foo as a remote target.
	if len(target) == 1 && ((target[0] >= 'a' && target[0] <= 'z') || (target[0] >= 'A' && target[0] <= 'Z')) {
		return "", "", false
	}
	return target, remotePath, true
}

// cp copies a file directly over the SFTP files relay to or from an active run
// or running machine.
func cp(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("cp", flag.ContinueOnError)
	user := fs.String("user", "", "Linux user inside the VM (default jinn)")
	overwrite := fs.Bool("overwrite", false, "replace existing remote file atomically")
	pos, err := parseTargetFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usageError("usage: jinn cp [--user USER] [--overwrite] LOCAL TARGET:PATH | TARGET:PATH LOCAL")
	}
	c, err := client()
	if err != nil {
		return err
	}
	if target, rpath, ok := splitRemote(pos[1]); ok {
		fc, err := openFilesClient(ctx, c, target, *user)
		if err != nil {
			return err
		}
		defer closeFilesClient(fc)
		abs := resolveRemotePath(rpath)
		if err := uploadLocalFile(ctx, fc, pos[0], abs, *overwrite); err != nil {
			return err
		}
		if asJSON {
			emit(map[string]any{"type": "put", "target": target, "path": abs})
		}
		return nil
	}
	target, rpath, ok := splitRemote(pos[0])
	if !ok {
		return usageError("one side of jinn cp must be TARGET:PATH (run_… or machine)")
	}
	fc, err := openFilesClient(ctx, c, target, *user)
	if err != nil {
		return err
	}
	defer closeFilesClient(fc)
	abs := resolveRemotePath(rpath)
	if err := downloadRemoteFile(ctx, fc, abs, pos[1]); err != nil {
		return err
	}
	if asJSON {
		emit(map[string]any{"type": "get", "target": target, "path": abs, "to": pos[1]})
	}
	return nil
}
