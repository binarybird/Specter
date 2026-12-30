package host

import (
	"context"
	"fmt"
	"testing"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
)

type pictures struct {
	Control
	size int
}

func (p pictures) ImageBytes(_ context.Context, _ control.AgentRef, hash string) ([]byte, error) {
	if hash == "gone" {
		return nil, &control.Error{Code: "NotFound"}
	}
	return make([]byte, p.size), nil
}

func shot(hashes ...string) model.Message {
	r := model.ToolResult{Text: "shot"}
	for _, h := range hashes {
		r.Images = append(r.Images, model.Image{Type: "image/png", Hash: h})
	}
	return resultMessage(r)
}

// shown gives, for each image, whether it is sent.
func shown(t *testing.T, size int, ms []model.Message) (s string) {
	t.Helper()
	a := &agent{h: &Host{Options: Options{Control: pictures{size: size}}}}
	out, err := a.withImages(ctx, ms)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range out {
		for _, r := range m.ToolResults {
			for _, i := range r.Images {
				switch {
				case i.Bytes != nil:
					s += "x"
				case i.Note == "":
					s += "?"
				default:
					s += "-"
				}
			}
		}
	}
	for _, m := range ms {
		for _, r := range m.ToolResults {
			for _, i := range r.Images {
				if i.Bytes != nil || i.Note != "" {
					t.Error("the history was changed")
				}
			}
		}
	}
	return s
}

func TestWithImages(t *testing.T) {
	if got := shown(t, 9, []model.Message{{Role: "user", Text: "go"}, shot("a", "gone"), shot(), shot("b")}); got != "x?x" {
		t.Error(got)
	}
	var many []model.Message
	for i := range 31 {
		many = append(many, shot(fmt.Sprint(i)))
	}
	for n, want := range map[int]int{20: 0, 21: 10, 30: 10, 31: 20} {
		got := shown(t, 9, many[:n])
		for i, c := range got {
			if (c == '-') != (i < want) {
				t.Errorf("%d images: %s", n, got)
				break
			}
		}
	}
	if got := shown(t, 5<<20, many[:9]); got != "--------x" {
		t.Error(got)
	}
	if got := shown(t, 5<<20, many[:14]); got != "----------xxxx" {
		t.Error(got)
	}
	if n := tokensOf(shot("a", "b")); n < 3200 || n > 3300 || tokensOf([]model.Message{shot("a")}) < 1600 {
		t.Errorf("%d tokens", n)
	}
}
