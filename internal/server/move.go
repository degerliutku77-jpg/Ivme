package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"ivme/internal/download"
	"ivme/internal/hw"
	"ivme/internal/library"
)

// Moving models: after the user picks another drive, the models already
// downloaded can follow. It runs as a job in the download queue, so it
// shows progress, can be canceled and never competes with a download for
// the disk.

// elsewhere counts the models outside the current models folder.
func (a *App) elsewhere() (n int, size int64) {
	for _, m := range a.Lib.Elsewhere() {
		n++
		size += m.Size
	}
	return
}

func folderSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

func (a *App) handleMoveModels(w http.ResponseWriter, r *http.Request) {
	id, err := a.MoveModels()
	if err != nil {
		fail(w, 409, err)
		return
	}
	writeJSON(w, 202, map[string]string{"id": id})
}

// MoveModels queues a job that moves every model kept elsewhere into the
// current models folder.
func (a *App) MoveModels() (string, error) {
	for _, s := range a.DL.List() {
		if s.Kind == "move" && (s.State == download.Queued || s.State == download.Running) {
			return s.ID, nil
		}
	}
	if !a.Lib.RootAvailable() {
		return "", fmt.Errorf("the models folder %s cannot be reached", a.Lib.Root())
	}
	var n int
	var size int64
	for _, m := range a.Lib.Elsewhere() {
		n++
		size += folderSize(m.Dir)
	}
	if n == 0 {
		return "", errors.New("all models are already in this folder")
	}
	root := a.Lib.Root()
	job := &download.Job{
		Title:    fmt.Sprintf("%d → %s", n, root),
		Kind:     "move",
		Meta:     map[string]string{"count": strconv.Itoa(n), "to": root},
		WorkSize: size,
	}
	job.Work = func(ctx context.Context, j *download.Job, progress func(int64)) error {
		return a.moveAll(ctx, root, size, progress)
	}
	job.OnCancel = func(*download.Job) { removeMoving(root) }
	return a.DL.Add(job), nil
}

func (a *App) moveAll(ctx context.Context, root string, total int64, progress func(int64)) error {
	models := a.Lib.Elsewhere()
	var left int64
	sizes := make([]int64, len(models))
	for i, m := range models {
		sizes[i] = folderSize(m.Dir)
		left += sizes[i]
	}
	done := max(total-left, 0) // moved before a pause
	progress(done)
	fat := hw.IsFAT(hw.FileSystem(root))
	for i, m := range models {
		if err := ctx.Err(); err != nil {
			return err
		}
		if fat {
			if big := largestFile(m.Dir); big > hw.MaxFATFile {
				return fmt.Errorf("%s has a %.1f GB file, but the drive at %s is formatted as FAT32, which cannot store files over 4 GB; reformat it as exFAT or NTFS", m.Name, float64(big)/1e9, root)
			}
		}
		if err := a.moveOne(ctx, m, root, func(n int64) { progress(done + n) }); err != nil {
			removeMoving(root)
			return fmt.Errorf("moving %s: %w", m.Name, err)
		}
		done += sizes[i]
		progress(done)
	}
	return nil
}

func (a *App) moveOne(ctx context.Context, m library.Model, root string, progress func(int64)) error {
	src := m.Dir
	dst := freeDir(filepath.Join(root, filepath.Base(src)))
	// The engine keeps the files open, and Windows cannot move open files.
	if a.Run.Status().ModelID == m.ID {
		a.Run.Stop()
	}
	if err := os.Rename(src, dst); err == nil {
		// Same drive: instant.
		return a.Lib.Moved(m.ID, dst)
	}
	size := folderSize(src)
	if a.DL.DiskFree != nil {
		if free := a.DL.DiskFree(root); free > 0 && uint64(size)+64<<20 > free {
			return fmt.Errorf("%w: %.1f GB needed, %.1f GB free", download.ErrNoSpace, float64(size)/1e9, float64(free)/1e9)
		}
	}
	tmp := dst + ".moving"
	os.RemoveAll(tmp)
	if err := copyTree(ctx, src, tmp, progress); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := a.Lib.Moved(m.ID, dst); err != nil {
		return err
	}
	if a.Run.Status().ModelID == m.ID {
		a.Run.Stop() // started again from the old copy while it was copied
	}
	if a.Lib.InsideModels(src) {
		if err := os.RemoveAll(src); err != nil {
			a.Log.Printf("move %s: could not delete the old copy %s: %v", m.ID, src, err)
		}
	}
	return nil
}

// freeDir returns dir, or dir-2, dir-3... if a folder of that name exists.
func freeDir(dir string) string {
	d := dir
	for n := 2; ; n++ {
		if _, err := os.Lstat(d); os.IsNotExist(err) {
			return d
		}
		d = dir + "-" + strconv.Itoa(n)
	}
}

// removeMoving deletes copies left half done by a canceled move.
func removeMoving(root string) {
	leftovers, _ := filepath.Glob(filepath.Join(root, "*.moving"))
	for _, d := range leftovers {
		os.RemoveAll(d)
	}
}

func largestFile(dir string) int64 {
	var big int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil && fi.Size() > big {
				big = fi.Size()
			}
		}
		return nil
	})
	return big
}

// copyTree copies the regular files under src to dst, reporting bytes copied.
func copyTree(ctx context.Context, src, dst string, progress func(int64)) error {
	var copied int64
	buf := make([]byte, 4<<20)
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.Create(target)
		if err != nil {
			return err
		}
		for {
			if err := ctx.Err(); err != nil {
				out.Close()
				return err
			}
			n, rerr := in.Read(buf)
			if n > 0 {
				if _, err := out.Write(buf[:n]); err != nil {
					out.Close()
					return err
				}
				copied += int64(n)
				progress(copied)
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				out.Close()
				return rerr
			}
		}
		if err := out.Sync(); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}
