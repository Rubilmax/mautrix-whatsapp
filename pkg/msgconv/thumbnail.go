// mautrix-whatsapp - A Matrix-WhatsApp puppeting bridge.
// Copyright (C) 2024 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package msgconv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmime"
	"go.mau.fi/util/exos"
	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"golang.org/x/image/draw"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const thumbnailMaxSize = 72
const thumbnailMinSize = 24

const (
	maxVideoThumbnailBytes  = 4 * 1024 * 1024
	maxVideoThumbnailPixels = 4096 * 4096
	videoThumbnailTimeout   = 5 * time.Second
)

func reuploadVideoThumbnail(ctx context.Context, msg *waE2E.VideoMessage, info *event.FileInfo) {
	var data []byte
	if path := msg.GetThumbnailDirectPath(); path != "" {
		var err error
		data, err = downloadVideoThumbnail(ctx, msg, path)
		if err != nil {
			zerolog.Ctx(ctx).Debug().Err(err).Msg("Failed to download video thumbnail")
			data = nil
		}
	}
	inline := msg.GetJPEGThumbnail()
	if len(data) == 0 && len(inline) == 0 {
		return
	}
	uploadCtx, cancel := context.WithTimeout(ctx, videoThumbnailTimeout)
	defer cancel()
	roomID := getPortal(ctx).MXID
	if thumbnailInfo := videoThumbnailInfo(ctx, data); thumbnailInfo != nil && reuploadThumbnail(uploadCtx, roomID, info, data, thumbnailInfo) {
		return
	}
	if uploadCtx.Err() != nil {
		return
	}
	if thumbnailInfo := videoThumbnailInfo(ctx, inline); thumbnailInfo != nil {
		// Matrix uploads may encrypt the bytes in place.
		reuploadThumbnail(uploadCtx, roomID, info, bytes.Clone(inline), thumbnailInfo)
	}
}

func downloadVideoThumbnail(ctx context.Context, msg *waE2E.VideoMessage, path string) ([]byte, error) {
	// whatsmeow's DownloadThumbnail only supports link previews.
	const mediaVideoThumbnail whatsmeow.MediaType = "WhatsApp Video Thumbnail Keys"
	encHash, hash, mediaKey := msg.GetThumbnailEncSHA256(), msg.GetThumbnailSHA256(), msg.GetMediaKey()
	if len(hash) != sha256.Size {
		return nil, whatsmeow.ErrInvalidMediaSHA256
	}
	if len(encHash) == 0 || bytes.Equal(encHash, hash) {
		encHash, mediaKey = nil, nil
	}
	// whatsmeow appends query parameters with an ampersand.
	if !strings.Contains(path, "?") {
		path += "?"
	}
	file, cleanup, err := exos.CreateTemp("whatsapp-video-thumbnail")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	downloadCtx, cancel := context.WithTimeout(ctx, videoThumbnailTimeout)
	defer cancel()
	err = getClient(ctx).DownloadMediaWithPathToFile(
		downloadCtx, path, encHash, hash, mediaKey, mediaVideoThumbnail, "thumbnail-video", false, videoThumbnailFile{file},
	)
	if err != nil {
		return nil, err
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(file)
}

type videoThumbnailFile struct {
	whatsmeow.File
}

// ReadFrom bounds the CDN response as whatsmeow copies it into the file.
func (file videoThumbnailFile) ReadFrom(src io.Reader) (int64, error) {
	// Each download attempt must replace any data written by previous attempts.
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	if err := file.Truncate(0); err != nil {
		return 0, err
	}
	size, err := io.Copy(file.File, io.LimitReader(src, maxVideoThumbnailBytes+1))
	if size > maxVideoThumbnailBytes {
		return size, fmt.Errorf("video thumbnail exceeds %d bytes", maxVideoThumbnailBytes)
	}
	return size, err
}

func videoThumbnailInfo(ctx context.Context, data []byte) *event.FileInfo {
	if len(data) == 0 {
		return nil
	}
	if len(data) > maxVideoThumbnailBytes {
		zerolog.Ctx(ctx).Debug().Int("size", len(data)).Msg("Video thumbnail exceeds size limit")
		return nil
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err == nil {
		if config.Width <= 0 || config.Height <= 0 || config.Width > maxVideoThumbnailPixels/config.Height {
			zerolog.Ctx(ctx).Debug().Int("width", config.Width).Int("height", config.Height).Msg("Video thumbnail exceeds dimension limit")
			return nil
		}
		_, _, err = image.Decode(bytes.NewReader(data))
	}
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Msg("Failed to decode video thumbnail")
		return nil
	}
	return &event.FileInfo{
		Width:    config.Width,
		Height:   config.Height,
		Size:     len(data),
		MimeType: http.DetectContentType(data),
	}
}

func reuploadThumbnail(ctx context.Context, roomID id.RoomID, info *event.FileInfo, data []byte, thumbnailInfo *event.FileInfo) bool {
	url, file, err := getIntent(ctx).UploadMedia(
		ctx, roomID, data, "thumbnail"+exmime.ExtensionFromMimetype(thumbnailInfo.MimeType), thumbnailInfo.MimeType,
	)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to reupload thumbnail")
		return false
	}
	info.ThumbnailURL = url
	info.ThumbnailFile = file
	info.ThumbnailInfo = thumbnailInfo
	return true
}

func createThumbnailAndGetSize(source io.Reader, pngThumbnail bool) ([]byte, int, int, error) {
	src, err := decodeImage(source)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("failed to decode thumbnail: %w", err)
	}
	imageBounds := src.Bounds()
	width, height := imageBounds.Max.X, imageBounds.Max.Y
	var img image.Image
	if width <= thumbnailMaxSize && height <= thumbnailMaxSize {
		// No need to resize
		img = src
	} else {
		if width == height {
			width = thumbnailMaxSize
			height = thumbnailMaxSize
		} else if width < height {
			width /= height / thumbnailMaxSize
			height = thumbnailMaxSize
		} else {
			height /= width / thumbnailMaxSize
			width = thumbnailMaxSize
		}
		if width < thumbnailMinSize {
			width = thumbnailMinSize
		}
		if height < thumbnailMinSize {
			height = thumbnailMinSize
		}
		dst := image.NewRGBA(image.Rect(0, 0, width, height))
		draw.NearestNeighbor.Scale(dst, dst.Rect, src, src.Bounds(), draw.Over, nil)
		img = dst
	}

	var buf bytes.Buffer
	if pngThumbnail {
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: jpeg.DefaultQuality})
	}
	if err != nil {
		return nil, width, height, fmt.Errorf("failed to re-encode thumbnail: %w", err)
	}
	return buf.Bytes(), width, height, nil
}

func createThumbnail(source io.Reader, png bool) ([]byte, error) {
	data, _, _, err := createThumbnailAndGetSize(source, png)
	return data, err
}

func createVideoThumbnail(ctx context.Context, source *os.File, mime string) ([]byte, error) {
	demuxer := ffmpeg.DemuxerFromMime(mime)
	if demuxer == "" {
		return nil, fmt.Errorf("%w %s for thumbnail", bridgev2.ErrUnsupportedMediaType, mime)
	}
	framePath, err := ffmpeg.ConvertPath(ctx, source.Name(), ".jpg", []string{"-f", demuxer}, []string{"-frames:v", "1", "-vf", "scale='if(gt(iw,ih),min(960,iw),-2)':'if(gt(iw,ih),-2,min(960,ih))'", "-update", "1", "-f", "image2"}, false)
	if err != nil {
		return nil, fmt.Errorf("failed to extract first frame: %w", err)
	}
	var frameFile *os.File
	defer func() {
		if frameFile != nil {
			_ = frameFile.Close()
		}
		_ = os.Remove(framePath)
	}()
	frameFile, err = os.Open(framePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open first frame: %w", err)
	}
	return createThumbnail(frameFile, false)
}

func (mc *MessageConverter) downloadThumbnail(ctx context.Context, original *os.File, thumbnailURL id.ContentURIString, thumbnailFile *event.EncryptedFileInfo, png bool) (thumbnail []byte, err error) {
	if len(thumbnailURL) > 0 || thumbnailFile != nil {
		downloadErr := mc.Bridge.Bot.DownloadMediaToFile(ctx, thumbnailURL, thumbnailFile, false, func(file *os.File) error {
			thumbnail, err = createThumbnail(file, png)
			return nil
		})
		if downloadErr == nil {
			return
		}
		zerolog.Ctx(ctx).Warn().Err(downloadErr).Msg("Failed to download thumbnail in event, falling back to generating thumbnail from source")
	}
	return createThumbnail(original, png)
}
