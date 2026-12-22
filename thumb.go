package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

const (
	// thumbDirName holds thumbnails inside the cache directory. It is a
	// sibling of the per-source rendition directories and is never one itself.
	thumbDirName   = "thumbs"
	thumbWidth     = 480
	thumbPosition  = 0.10 // fraction of the way into the file
	thumbRunLimit  = 60 * time.Second
	thumbWaitLimit = 30 * time.Second
	thumbParallel  = 2
)

var errThumbnail = errors.New("thumbnail could not be made")

// thumbJob is one thumbnail being made; waiters block on done.
type thumbJob struct {
	done chan struct{}
	err  error // valid once done is closed
}

// thumbPath is where the thumbnail of one version of src lives.
func (t *Transcoder) thumbPath(src string) (string, error) {
	fi, err := os.Stat(src)
	if err != nil {
		return "", err
	}
	return filepath.Join(t.cacheDir, thumbDirName, sourceKey(src, fi)+".jpg"), nil
}

// thumbArgs builds the command that writes one frame, about a tenth of the
// way into src, as a JPEG 480 pixels wide at dst.
func (t *Transcoder) thumbArgs(src, dst string, info MediaInfo) []string {
	filter := fmt.Sprintf("scale=%d:-2", thumbWidth)
	if info.HDR && t.tonemap {
		filter += tonemapFilter
	}
	filter += ",format=yuvj420p"
	return []string{"-nostdin", "-hide_banner", "-loglevel", "error",
		// Seeking before the input is fast however long the file is.
		"-ss", strconv.FormatFloat(info.Duration*thumbPosition, 'f', 3, 64), "-i", src,
		"-map", "0:v:0", "-an", "-sn", "-dn",
		"-frames:v", "1", "-vf", filter, "-q:v", "4",
		"-f", "image2", "-y", dst,
	}
}

// Thumbnail returns the path of src's thumbnail, making it first if it does
// not exist. Requests for the same thumbnail share one ffmpeg process, and
// the wait is bounded by ctx and thumbWaitLimit.
func (t *Transcoder) Thumbnail(ctx context.Context, src string) (string, error) {
	dst, err := t.thumbPath(src)
	if err != nil {
		return "", err
	}
	if fileExists(dst) {
		return dst, nil
	}

	t.mu.Lock()
	job := t.thumbJobs[dst]
	if job == nil {
		job = &thumbJob{done: make(chan struct{})}
		t.thumbJobs[dst] = job
		go t.makeThumbnail(src, dst, job)
	}
	t.mu.Unlock()

	timer := time.NewTimer(thumbWaitLimit)
	defer timer.Stop()
	select {
	case <-job.done:
		if job.err != nil {
			return "", job.err
		}
		return dst, nil
	case <-ctx.Done():
		return "", ctx.Err()
	case <-timer.C:
		return "", errSlow
	}
}

// makeThumbnail runs in its own goroutine so that a viewer who goes away does
// not abandon a thumbnail others are waiting for.
func (t *Transcoder) makeThumbnail(src, dst string, job *thumbJob) {
	defer func() {
		t.mu.Lock()
		delete(t.thumbJobs, dst)
		t.mu.Unlock()
		close(job.done)
	}()

	select {
	case t.thumbSem <- struct{}{}:
		defer func() { <-t.thumbSem }()
	case <-t.stop:
		job.err = errThumbnail
		return
	}
	if fileExists(dst) {
		return
	}
	info, err := t.Probe(src)
	if err != nil {
		job.err = err
		return
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		job.err = err
		return
	}
	// A temporary name in the same directory, renamed into place once ffmpeg
	// has finished, so a half-written file is never served.
	tmp := dst + ".tmp"
	defer os.Remove(tmp)
	ctx, cancel := context.WithTimeout(context.Background(), thumbRunLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, t.ffmpeg, t.thumbArgs(src, tmp, info)...).CombinedOutput()
	if err != nil {
		job.err = fmt.Errorf("%w: %v: %s", errThumbnail, err, out)
		return
	}
	if fi, err := os.Stat(tmp); err != nil || fi.Size() == 0 {
		job.err = errThumbnail
		return
	}
	job.err = os.Rename(tmp, dst)
}

// PrepareThumbnails starts making the thumbnails of srcs in the background,
// a few at a time, and returns at once.
func (t *Transcoder) PrepareThumbnails(srcs []string) {
	go func() {
		var wg sync.WaitGroup
		queue := make(chan string)
		for i := 0; i < thumbParallel; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for src := range queue {
					ctx, cancel := context.WithTimeout(context.Background(), thumbRunLimit+thumbWaitLimit)
					_, err := t.Thumbnail(ctx, src)
					cancel()
					if err != nil {
						logThumbnailFailure(src, err)
					}
				}
			}()
		}
		for _, src := range srcs {
			select {
			case queue <- src:
			case <-t.stop:
				close(queue)
				wg.Wait()
				return
			}
		}
		close(queue)
		wg.Wait()
	}()
}

// formatDuration renders seconds as m:ss, or h:mm:ss from an hour up.
func formatDuration(seconds float64) string {
	n := int(seconds + 0.5)
	if n < 0 {
		n = 0
	}
	if n >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", n/3600, n%3600/60, n%60)
	}
	return fmt.Sprintf("%d:%02d", n/60, n%60)
}

func logThumbnailFailure(src string, err error) {
	log.Printf("thumbnail for %s: %v", filepath.Base(src), err)
}
