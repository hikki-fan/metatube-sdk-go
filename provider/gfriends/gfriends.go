package gfriends

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"slices"
	"sync"
	"time"

	"golang.org/x/text/language"

	"github.com/metatube-community/metatube-sdk-go/collection/maps"
	"github.com/metatube-community/metatube-sdk-go/common/fetch"
	"github.com/metatube-community/metatube-sdk-go/model"
	"github.com/metatube-community/metatube-sdk-go/provider"
	"github.com/metatube-community/metatube-sdk-go/provider/internal/scraper"
)

var (
	_ provider.ActorProvider = (*Gfriends)(nil)
	_ provider.ActorSearcher = (*Gfriends)(nil)
)

const (
	Name     = "Gfriends"
	Priority = 1000 - 1
)

const gFriendsID = "gfriends-id"

const (
	baseURL    = "https://github.com/gfriends/gfriends"
	contentURL = "https://raw.githubusercontent.com/gfriends/gfriends/master/Content/%s/%s"
	jsonURL    = "https://raw.githubusercontent.com/gfriends/gfriends/master/Filetree.json"
)

type Gfriends struct {
	*scraper.Scraper
}

func New() *Gfriends {
	return &Gfriends{scraper.NewDefaultScraper(
		Name, baseURL, Priority,
		language.Japanese,
		scraper.WithDisableCookies(),
	)}
}

func (gf *Gfriends) GetActorInfoByID(id string) (*model.ActorInfo, error) {
	images, err := _fileTree.query(id)
	if len(images) == 0 {
		if err != nil {
			return nil, err
		}
		return nil, provider.ErrInfoNotFound
	}
	return &model.ActorInfo{
		ID:       id,
		Name:     id,
		Provider: gf.Name(),
		Homepage: gf.formatURL(id),
		Aliases:  []string{},
		Images:   images,
	}, nil
}

func (gf *Gfriends) formatURL(id string) string {
	u, _ := url.Parse(baseURL)
	q := u.Query()
	q.Set(gFriendsID, id)
	u.RawQuery = q.Encode()
	return u.String()
}

func (gf *Gfriends) ParseActorIDFromURL(rawURL string) (string, error) {
	homepage, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	return homepage.Query().Get(gFriendsID), nil
}

func (gf *Gfriends) GetActorInfoByURL(u string) (*model.ActorInfo, error) {
	id, err := gf.ParseActorIDFromURL(u)
	if err != nil {
		return nil, err
	}
	return gf.GetActorInfoByID(id)
}

func (gf *Gfriends) SearchActor(keyword string) (results []*model.ActorSearchResult, err error) {
	var info *model.ActorInfo
	if info, err = gf.GetActorInfoByID(keyword); err == nil && info.IsValid() {
		results = []*model.ActorSearchResult{info.ToSearchResult()}
	}
	return
}

var (
	_fileTree = newFileTree(2 * time.Hour)
	_fetcher  = fetch.Default(&fetch.Config{Timeout: 5 * time.Second})
)

type directory = maps.OrderedMap[string, *maps.OrderedMap[string, string]]

type fileTree struct {
	mu      sync.Mutex
	ttl     time.Duration
	next    time.Time
	current *directory
	lastErr error
}

func newFileTree(wait time.Duration) *fileTree {
	return &fileTree{ttl: wait}
}

// Readers keep an immutable snapshot. A failed refresh cannot partially overwrite it.
func (ft *fileTree) snapshot() (*directory, error) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if time.Now().Before(ft.next) {
		return ft.current, ft.lastErr
	}
	content, err := loadDirectory()
	ft.lastErr = err
	if err != nil {
		ft.next = time.Now().Add(time.Minute)
	} else {
		ft.current = content
		ft.next = time.Now().Add(ft.ttl)
	}
	return ft.current, err
}

func (ft *fileTree) query(s string) (images []string, err error) {
	content, err := ft.snapshot()
	if content == nil {
		return nil, err
	}
	for co, am := range content.Iterator() {
		for n, p := range am.Iterator() {
			if n[:len(n)-len(path.Ext(n))] == s /* exact match */ {
				if u, e := url.Parse(fmt.Sprintf(contentURL, co, p)); e == nil {
					images = append(images, u.String())
				}
			}
		}
	}
	slices.Reverse(images) // descending
	return
}

func loadDirectory() (*directory, error) {
	resp, err := _fetcher.Fetch(jsonURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var index struct {
		Content *directory `json:"Content"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&index); err != nil {
		return nil, err
	}
	if index.Content == nil || index.Content.Len() == 0 {
		return nil, provider.ErrIncompleteMetadata
	}
	for _, photos := range index.Content.Iterator() {
		if photos == nil {
			return nil, provider.ErrIncompleteMetadata
		}
	}
	return index.Content, nil
}

func init() {
	provider.Register(Name, New)
}
