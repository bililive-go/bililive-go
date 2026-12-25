package acfun

import (
	"encoding/json"
	"net/url"
	"sort"

	"github.com/bililive-go/bililive-go/src/pkg/utils"
)

type representation struct {
	Url   string `json:"url"`
	Level int    `json:"level"`
}

type representations []representation

func (r representations) Len() int { return len(r) }

func (r representations) Less(i, j int) bool {
	return r[i].Level > r[j].Level
}

func (r representations) Swap(i, j int) {
	r[i], r[j] = r[j], r[i]
}

func (r representations) GenUrls() ([]*url.URL, error) {
	urls := make([]string, r.Len())
	for idx, item := range r {
		urls[idx] = item.Url
	}
	return utils.GenUrls(urls...)
}

func newRepresentationsFromJSON(s string) (representations, error) {
	rs := make(representations, 0)
	if err := json.Unmarshal([]byte(s), &rs); err != nil {
		return nil, err
	}
	sort.Stable(rs)
	return rs, nil
}
