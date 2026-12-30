package host

import (
	"context"
	"slices"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
)

// Providers limit the images in one request. What is left out changes only with
// every tenth image, so that most requests begin like the one before.
const (
	maxShown      = 20
	maxShownBytes = 20 << 20
	leftOut       = 10
)

const olderImage = "(older image, no longer shown)"

// withImages loads the images of a conversation for one call. Those that are no
// longer kept, and the oldest of too many, are replaced by a note.
func (a *agent) withImages(ctx context.Context, ms []model.Message) ([]model.Message, error) {
	out := slices.Clone(ms)
	var all []*model.Image
	for i := range out {
		if !slices.ContainsFunc(out[i].ToolResults, func(r model.ToolResult) bool { return len(r.Images) > 0 }) {
			continue
		}
		out[i].ToolResults = slices.Clone(out[i].ToolResults)
		for j := range out[i].ToolResults {
			r := &out[i].ToolResults[j]
			r.Images = slices.Clone(r.Images)
			for k := range r.Images {
				all = append(all, &r.Images[k])
			}
		}
	}
	if len(all) > maxShown {
		n := (len(all) - maxShown + leftOut - 1) / leftOut * leftOut
		for _, i := range all[:n] {
			i.Note = olderImage
		}
		all = all[n:]
	}
	size := 0
	for _, i := range all {
		b, err := a.h.Control.ImageBytes(ctx, a.ref, i.Hash)
		if err != nil && control.Code(err) != "NotFound" {
			return nil, err
		}
		i.Bytes = b
		size += len(b)
	}
	for size > maxShownBytes {
		n := min(leftOut, len(all)-1)
		for _, i := range all[:n] {
			size -= len(i.Bytes)
			i.Bytes, i.Note = nil, olderImage
		}
		all = all[n:]
		if n == 0 {
			break
		}
	}
	return out, nil
}
