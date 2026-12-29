package tui

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Bounds of an entry's image cache. The newest picture is kept whatever its
// size, which ui.MaxImageBytes bounds.
const (
	imageCacheFiles = 32
	imageCacheBytes = 32 << 20
	// imageCacheViews is how many drawings are kept of one picture: a frame can
	// lay an entry out at two widths, in a quote and out of one.
	imageCacheViews = 4
)

// imageCache keeps the workspace images an entry names while it streams. A line
// that names one is laid out whole for every frame until it ends, and a frame
// must not read and decode the file each time. The entry lends it to the theme
// it draws with, as it does its scrubber. A nil cache keeps nothing.
type imageCache struct {
	files []*cachedImage // the one used last at the end
}

// cachedImage is a file as it was read, or why it could not be, and its
// drawings.
type cachedImage struct {
	root    string
	key     string
	info    os.FileInfo
	att     ui.ImageAttachment
	err     error
	refused bool
	views   []imageView
}

// imageViewKey is all that a picture's rows depend on besides its file.
type imageViewKey struct {
	cols     int
	theme    string
	fg, bg   render.Color
	profile  render.Profile
	unicode  bool
	graphics render.GraphicsProtocol
}

// imageView is the rows of a picture without its header.
type imageView struct {
	key  imageViewKey
	rows []render.Line
	span *entryImageSpan
}

// pictures is the cache an entry draws with, or nil once it has stopped growing.
func (e *Entry) pictures() *imageCache {
	if e.settled {
		return nil
	}
	return &e.images
}

// load is a workspace image, read through treefile (*os.Root) handles and read
// again only when its handle-checked metadata changes. Targets refused by
// lexical checks do zero filesystem I/O, and targets refused by treefile
// (symlinks, hardlinks, FIFOs, oversized files) are cached to avoid repeated
// probes on every render frame.
func (c *imageCache) load(root, target string) (*cachedImage, error) {
	_, rel, err := ui.ResolveWorkspaceImage(root, target)
	if err != nil {
		return nil, err
	}
	if c != nil {
		for i, f := range c.files {
			if f.root == root && f.key == rel && f.refused {
				c.files = slices.Delete(c.files, i, i+1)
				c.files = append(c.files, f)
				return f, f.err
			}
		}
	}
	parent, leaf, err := ui.OpenWorkspaceImageDir(root, rel)
	if err != nil {
		if c != nil && errors.Is(err, treefile.ErrRefused) {
			f := &cachedImage{root: root, key: rel, err: err, refused: true}
			c.files = append(c.files, f)
			c.trim()
			return f, err
		}
		return nil, err
	}
	defer func() { _ = parent.Close() }()

	// Inspected through the *os.Root handle ahead of the read, so that a write
	// between the two is seen and symlinks are refused without following.
	info, err := parent.Lstat(leaf)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		refErr := fmt.Errorf("%w: %q is not a regular file", treefile.ErrRefused, rel)
		if c != nil {
			f := &cachedImage{root: root, key: rel, info: info, err: refErr, refused: true}
			c.files = append(c.files, f)
			c.trim()
			return f, refErr
		}
		return nil, refErr
	}
	if c != nil {
		for i, f := range c.files {
			if f.root != root || f.key != rel {
				continue
			}
			c.files = slices.Delete(c.files, i, i+1)
			if f.info != nil && os.SameFile(f.info, info) && f.info.Size() == info.Size() && f.info.ModTime().Equal(info.ModTime()) {
				c.files = append(c.files, f)
				return f, f.err
			}
			break
		}
	}
	f := &cachedImage{root: root, key: rel, info: info}
	f.att, f.err = loadWorkspaceImage(parent, leaf, rel)
	if errors.Is(f.err, treefile.ErrRefused) {
		f.refused = true
	}
	// A file that is no image or was refused stays cached until it changes (or
	// is evicted). One that could not be opened due to a transient I/O error
	// may be readable next time.
	var unread *fs.PathError
	if c != nil && (f.refused || !errors.As(f.err, &unread)) {
		c.files = append(c.files, f)
		c.trim()
	}
	return f, f.err
}

// preview is the rows under the header of a picture named in Markdown.
func (c *imageCache) preview(f *cachedImage, alt string, th Theme, width int) ([]render.Line, *entryImageSpan) {
	key := imageViewKey{
		cols: min(width, imagePreviewMaxCols), theme: th.Name, fg: th.Fg, bg: th.Bg,
		profile: th.Profile, unicode: th.Unicode, graphics: th.Graphics,
	}
	i := slices.IndexFunc(f.views, func(v imageView) bool { return v.key == key })
	if i < 0 {
		rows, span := renderImageAttachment(f.att, th, width, false)
		if len(rows) > 0 {
			rows = rows[1:]
		}
		for j := range rows {
			rows[j] = slices.Clip(rows[j]) // appending to a kept row must copy it
		}
		if len(f.views) == imageCacheViews {
			f.views = slices.Delete(f.views, 0, 1)
		}
		f.views = append(f.views, imageView{key: key, rows: rows, span: span})
		i = len(f.views) - 1
		c.trim()
	}
	v := f.views[i]
	if v.span == nil {
		return v.rows, nil
	}
	span := *v.span
	span.Attachment.Alt = alt
	return v.rows, &span
}

// trim drops the pictures used longest ago until the rest are within bounds.
func (c *imageCache) trim() {
	if c == nil {
		return
	}
	held, keep := 0, len(c.files)
	for i := len(c.files) - 1; i >= 0; i-- {
		held += c.files[i].size()
		if i < len(c.files)-1 && (held > imageCacheBytes || len(c.files)-i > imageCacheFiles) {
			break
		}
		keep = i
	}
	c.files = slices.Delete(c.files, 0, keep)
}

// size is about how many bytes a picture holds, its drawings included.
func (f *cachedImage) size() int {
	const spanBytes = 96
	n := len(f.att.Data)
	for _, v := range f.views {
		for _, row := range v.rows {
			for _, sp := range row {
				n += spanBytes + len(sp.Text)
			}
		}
	}
	return n
}
