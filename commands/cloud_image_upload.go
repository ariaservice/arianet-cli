package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/ariaservice/arianet-cli/internal/update"
	"github.com/spf13/cobra"
)

// A custom image can be uploaded from a local file instead of downloaded from
// a URL: POST /images with upload {size, file_name} creates it, then
// PUT /images/{id}/upload?offset=N takes the file in pieces, in order, one at
// a time. GET /images/{id}/upload says how much arrived, so a cut-off upload
// continues where it stopped.

const (
	// defaultImagePiece is the piece size when the API advises none.
	defaultImagePiece int64 = 16 << 20
	// maxImagePiece is the largest piece the API accepts.
	maxImagePiece int64 = 64 << 20
	// imageUploadRetries is how many times one piece is tried again after a
	// network error, a 5xx or a busy upload before the upload gives up.
	imageUploadRetries = 8
)

// imageUploadSleep waits between retries; tests replace it.
var imageUploadSleep = time.Sleep

// imageUploadState is the API's upload object.
type imageUploadState struct {
	Size      int64  `json:"size"`
	Received  int64  `json:"received"`
	PieceSize int64  `json:"piece_size"`
	State     string `json:"state"`
}

// imageFile is the local file being uploaded.
type imageFile struct {
	f    *os.File
	path string // as given, for the resume hint
	name string // base name, sent as file_name
	size int64
}

func (i *imageFile) Close() { _ = i.f.Close() }

// openImageFile opens path for an upload: a regular, non-empty file.
func openImageFile(path string) (*imageFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("--file: %w", err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("--file: %w", err)
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("--file %s is not a regular file", path)
	}
	if st.Size() == 0 {
		_ = f.Close()
		return nil, fmt.Errorf("--file %s is empty", path)
	}
	return &imageFile{f: f, path: path, name: filepath.Base(path), size: st.Size()}, nil
}

func imageUploadPath(id int64) string {
	return cloudCustomImage.itemPath(id) + "/upload"
}

// uploadAfterCreate sends the file of an image POST /images just created and
// returns the create answer with "upload" set to the upload's final state.
func uploadAfterCreate(cc *api.CloudClient, raw []byte, img *imageFile) ([]byte, error) {
	resp, err := decodeObject(raw)
	if err != nil {
		return nil, err
	}
	var created struct {
		Data struct {
			ID json.Number `json:"id"`
		} `json:"data"`
		Upload imageUploadState `json:"upload"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	id, err := created.Data.ID.Int64()
	if err != nil || id <= 0 {
		return nil, fmt.Errorf("the API answered no image ID for the upload")
	}
	st := created.Upload
	if st.Size == 0 {
		st.Size = img.size
	}
	if st.State == "" {
		st.State = "uploading"
	}
	final, err := runImageUpload(cc, id, img, st)
	if err != nil {
		return nil, err
	}
	resp["upload"] = final
	return json.Marshal(resp)
}

// runImageUpload uploads img from st.Received on with a progress line when
// stderr is a terminal. On failure it says how to continue.
func runImageUpload(cc *api.CloudClient, id int64, img *imageFile, st imageUploadState) (imageUploadState, error) {
	var progress func(int64)
	tty := update.IsTerminal(os.Stderr)
	if tty {
		progress = newUploadProgress(st.Received, st.Size)
	}
	final, err := uploadImagePieces(cc, id, img.f, st, progress)
	if tty {
		fmt.Fprintln(os.Stderr)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "  The upload of custom image #%d stopped at %s of %s. Continue it with:\n"+
			"    arianet cloud images upload-resume %d --file %s\n",
			id, siteBytes(final.Received), siteBytes(final.Size), id, img.path)
	}
	return final, err
}

// uploadImagePieces PUTs the file from st.Received to the end, one piece at
// a time, each streamed from the file. A wrong_offset answer moves to the
// offset the API has; a network error, a 5xx or upload_busy is retried with
// backoff after reading the upload's state again. It returns the last state
// known, also on error.
func uploadImagePieces(cc *api.CloudClient, id int64, f io.ReaderAt, st imageUploadState, progress func(sent int64)) (imageUploadState, error) {
	path := imageUploadPath(id)
	failures := 0
	for st.State == "uploading" && st.Received < st.Size {
		piece := st.PieceSize
		if piece <= 0 {
			piece = defaultImagePiece
		}
		piece = min(piece, maxImagePiece, st.Size-st.Received)

		var body io.Reader = io.NewSectionReader(f, st.Received, piece)
		if progress != nil {
			body = &offsetCounter{r: body, at: st.Received, report: progress}
		}
		var out struct {
			Data imageUploadState `json:"data"`
		}
		q := url.Values{"offset": {strconv.FormatInt(st.Received, 10)}}
		err := cc.Upload(http.MethodPut, path, q, body, piece, "application/octet-stream", &out)
		if err == nil {
			failures = 0
			if out.Data.Size == 0 {
				out.Data.Size = st.Size
			}
			if out.Data.PieceSize == 0 {
				out.Data.PieceSize = st.PieceSize
			}
			if out.Data.Received < st.Received || out.Data.State == "" {
				return st, fmt.Errorf("unexpected upload state from the API: %+v", out.Data)
			}
			st = out.Data
			if progress != nil {
				progress(st.Received)
			}
			continue
		}

		var apiErr *api.APIError
		isAPI := errors.As(err, &apiErr)
		code := ""
		if isAPI {
			code = strings.ToLower(apiErr.Code)
		}
		switch {
		case isAPI && apiErr.Status == http.StatusConflict && code == "wrong_offset":
			var at struct {
				Received *int64 `json:"received"`
			}
			if json.Unmarshal(apiErr.Body, &at) != nil || at.Received == nil || *at.Received < 0 || *at.Received > st.Size {
				return st, err
			}
			// Each jump counts as a failure so two sides that disagree
			// cannot loop for ever.
			if failures++; failures > imageUploadRetries {
				return st, err
			}
			st.Received = *at.Received
			if st.Received >= st.Size {
				return refreshUploadState(cc, id, st), nil
			}
			continue
		case isAPI && apiErr.Status == http.StatusConflict && code == "upload_closed":
			return st, fmt.Errorf("the upload of custom image #%d is closed: %s", id, apiErr.Message)
		case isAPI && apiErr.Status == http.StatusConflict && code == "upload_busy",
			isAPI && apiErr.Status >= 500,
			!isAPI && api.IsTransport(err):
			if failures++; failures > imageUploadRetries {
				return st, err
			}
			imageUploadSleep(uploadBackoff(failures))
			st = refreshUploadState(cc, id, st)
		default:
			return st, err
		}
	}
	return st, nil
}

// refreshUploadState reads GET /images/{id}/upload, keeping st when that fails.
func refreshUploadState(cc *api.CloudClient, id int64, st imageUploadState) imageUploadState {
	var out struct {
		Data imageUploadState `json:"data"`
	}
	if err := cc.Get(imageUploadPath(id), nil, &out); err != nil || out.Data.State == "" {
		return st
	}
	if out.Data.Size == 0 {
		out.Data.Size = st.Size
	}
	return out.Data
}

// uploadBackoff is 1, 2, 4... seconds, at most 30.
func uploadBackoff(failure int) time.Duration {
	d := time.Second << min(failure-1, 5)
	return min(d, 30*time.Second)
}

// offsetCounter reports the file offset reached while a piece is read.
type offsetCounter struct {
	r      io.Reader
	at     int64
	report func(int64)
}

func (o *offsetCounter) Read(b []byte) (int, error) {
	n, err := o.r.Read(b)
	o.at += int64(n)
	o.report(o.at)
	return n, err
}

// newUploadProgress returns a function that redraws one progress line on
// stderr (bytes, percent, speed, time left), at most every 200 ms.
func newUploadProgress(start, total int64) func(int64) {
	began := time.Now()
	var last time.Time
	return func(at int64) {
		if time.Since(last) < 200*time.Millisecond && at < total {
			return
		}
		last = time.Now()
		fmt.Fprintf(os.Stderr, "\r  Uploading %s", uploadProgressLine(at, start, total, time.Since(began)))
	}
}

// uploadProgressLine is "[bar] 30%  1.2 GiB / 4.0 GiB  25.0 MiB/s  ETA 1:52".
func uploadProgressLine(at, start, total int64, elapsed time.Duration) string {
	pct := 100
	if total > 0 {
		pct = int(at * 100 / total)
	}
	line := fmt.Sprintf("%s  %s / %s", printer.ProgressBar(pct, 100, 24), siteBytes(at), siteBytes(total))
	if sent := at - start; sent > 0 && elapsed > 0 {
		rate := float64(sent) / elapsed.Seconds()
		line += fmt.Sprintf("  %s/s", siteBytes(int64(rate)))
		if rate > 0 && at < total {
			line += "  ETA " + fmtElapsed(time.Duration(float64(total-at)/rate*float64(time.Second)))
		}
	}
	return line + "   "
}

// newCloudImageUploadResumeCmd continues a cut-off upload of a custom image.
func newCloudImageUploadResumeCmd() *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "upload-resume <id>",
		Short: "Continue a cut-off upload of a custom image's file",
		Long: `Continue uploading the file of a custom image created with "import --file"
from where the upload stopped. The file must be the same one (same size). The
import then runs in the background; follow it with: arianet cloud custom-images get <id>`,
		Example: `  arianet cloud images upload-resume 9 --file ./debian-12.qcow2
  arianet cloud custom-images upload-resume 9 --file ./debian-12.qcow2`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseCloudID(args[0], "custom image")
			if err != nil {
				return err
			}
			img, err := openImageFile(file)
			if err != nil {
				return err
			}
			defer img.Close()

			cc := requireCloud()
			var cur struct {
				Data imageUploadState `json:"data"`
			}
			if err := cc.Get(imageUploadPath(id), nil, &cur); err != nil {
				handleAPIError(err)
				return nil
			}
			st := cur.Data
			if st.Size != img.size {
				return fmt.Errorf("%s is %d bytes; custom image #%d expects %d bytes - is it the same file?",
					img.name, img.size, id, st.Size)
			}
			if st.State == "uploading" {
				if st, err = runImageUpload(cc, id, img, st); err != nil {
					handleAPIError(err)
					return nil
				}
			}
			if jsonMode() {
				printer.New(cfg.Output).PrintJSON(map[string]any{"data": st})
				return nil
			}
			switch st.State {
			case "uploading":
				return fmt.Errorf("the upload of custom image #%d is at %s of %s", id, siteBytes(st.Received), siteBytes(st.Size))
			case "processing":
				printer.Success(fmt.Sprintf("Custom image #%d: the whole file is uploaded; it is being imported.", id))
			default:
				printer.Success(fmt.Sprintf("Custom image #%d: the upload is %s.", id, printer.CleanLine(st.State)))
			}
			printer.Info(fmt.Sprintf("Follow it with: arianet cloud custom-images get %d", id))
			return nil
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "the image file being uploaded (required)")
	_ = cmd.MarkFlagRequired("file")
	return cmd
}
