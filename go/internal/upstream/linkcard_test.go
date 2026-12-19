package upstream

import "testing"

// vxTwitter lists the link preview thumbnail under media_extended. It is not a
// photo the author attached, and keeping it produced a fake photo with no title
// or description next to it.
func TestVXDropsCardImage(t *testing.T) {
	status := vxToStatus(map[string]any{
		"tweetID": "1",
		"text":    "body",
		"media_extended": []any{
			map[string]any{"type": "image", "url": "https://pbs.twimg.com/card_img/1/thumb?format=jpg"},
			map[string]any{"type": "image", "url": "https://pbs.twimg.com/media/photo.jpg"},
		},
	})
	media, _ := status["media"].(map[string]any)
	all, _ := media["all"].([]any)
	if len(all) != 1 {
		t.Fatalf("media.all = %#v", all)
	}
	item, _ := all[0].(map[string]any)
	if got := asText(item["url"]); got != "https://pbs.twimg.com/media/photo.jpg" {
		t.Fatalf("kept %q, want the photo", got)
	}
}
