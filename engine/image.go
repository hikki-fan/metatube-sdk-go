package engine

import (
	"context"
	"fmt"
	"image"
	"net/url"
	"regexp"
	"strings"

	"github.com/metatube-community/metatube-sdk-go/common/number"
	R "github.com/metatube-community/metatube-sdk-go/constant"
	"github.com/metatube-community/metatube-sdk-go/detector"
	"github.com/metatube-community/metatube-sdk-go/engine/providerid"
	"github.com/metatube-community/metatube-sdk-go/imageutil"
	"github.com/metatube-community/metatube-sdk-go/model"
	mt "github.com/metatube-community/metatube-sdk-go/provider"
)

// Default position constants for different kind of images.
const (
	defaultActorPrimaryImagePosition  = 0.5
	defaultMoviePrimaryImagePosition  = 1.0
	defaultMovieThumbImagePosition    = 0.5
	defaultMovieBackdropImagePosition = 0.0
	maxMovieImageFallbackAttempts     = 4
)

func (e *Engine) GetActorPrimaryImage(pid providerid.ProviderID) (image.Image, error) {
	return e.GetActorPrimaryImageContext(context.Background(), pid, R.PrimaryImageRatio, defaultActorPrimaryImagePosition, false)
}

func (e *Engine) GetActorPrimaryImageContext(ctx context.Context, pid providerid.ProviderID, ratio, pos float64, auto bool) (image.Image, error) {
	info, err := e.GetActorInfoByProviderIDContext(ctx, pid, true)
	if err != nil {
		return nil, err
	}
	for _, candidate := range info.ImageSources {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		img, err := e.actorPortrait(ctx, info.Provider, candidate, ratio, pos, auto)
		if err == nil && img != nil {
			return img, nil
		}
	}
	return nil, mt.ErrImageNotFound
}

// GetActorImageByURL preserves a manual choice while using the same anonymous client as the primary image.
func (e *Engine) GetActorImageByURL(ctx context.Context, pid providerid.ProviderID, raw string, ratio, pos float64, auto bool) (image.Image, error) {
	p, err := e.GetActorProviderByName(pid.Provider)
	if err != nil {
		return nil, err
	}
	return e.actorPortrait(ctx, p.Name(), model.ActorImage{Source: p.Name(), URL: raw}, ratio, pos, auto)
}

func (e *Engine) actorPortrait(ctx context.Context, primary string, candidate model.ActorImage, ratio, pos float64, auto bool) (image.Image, error) {
	if ratio < 0 {
		ratio = R.PrimaryImageRatio
	}
	if pos < 0 {
		pos = defaultActorPrimaryImagePosition
	}
	if e.actorImagePipeline != nil && usesPublicPortraits(primary) {
		img, err := e.actorImagePipeline.Image(ctx, candidate.URL)
		if err != nil || img == nil {
			return nil, mt.ErrImageNotFound
		}
		return cropImage(img, ratio, pos, auto, false), nil
	}
	var source mt.Provider
	if p, ok := e.actorProviders.Get(candidate.Source); ok {
		source = p
	} else if e.movieProviders != nil {
		source, _ = e.movieProviders.Get(candidate.Source)
	}
	if source == nil {
		for _, extra := range e.supplementSources {
			if extra.Name() == candidate.Source {
				source, _ = extra.(mt.Provider)
				break
			}
		}
	}
	if source == nil {
		return nil, mt.ErrProviderNotFound
	}
	return e.GetImageByURL(source, candidate.URL, ratio, pos, auto)
}

func (e *Engine) GetMoviePrimaryImage(pid providerid.ProviderID, ratio, pos float64) (image.Image, error) {
	url, info, err := e.getPreferredMovieImageURLAndInfo(pid, true)
	if err != nil {
		return nil, err
	}
	if ratio < 0 /* default primary ratio */ {
		ratio = R.PrimaryImageRatio
	}
	var auto bool
	if pos < 0 /* manual position disabled */ {
		pos = defaultMoviePrimaryImagePosition
		auto = number.RequiresFaceDetection(info.Number)
	}
	provider := e.MustGetMovieProviderByName(pid.Provider)
	return e.getMovieImageWithFallback(provider, pid, defaultMovieImageURLs(pid, url), ratio, pos, auto)
}

func (e *Engine) GetMovieThumbImage(pid providerid.ProviderID) (image.Image, error) {
	url, _, err := e.getPreferredMovieImageURLAndInfo(pid, false)
	if err != nil {
		return nil, err
	}
	provider := e.MustGetMovieProviderByName(pid.Provider)
	return e.getMovieImageWithFallback(provider, pid, defaultMovieImageURLs(pid, url),
		R.ThumbImageRatio, defaultMovieThumbImagePosition, false)
}

func (e *Engine) GetMovieBackdropImage(pid providerid.ProviderID) (image.Image, error) {
	url, _, err := e.getPreferredMovieImageURLAndInfo(pid, false)
	if err != nil {
		return nil, err
	}
	provider := e.MustGetMovieProviderByName(pid.Provider)
	return e.getMovieImageWithFallback(provider, pid, defaultMovieImageURLs(pid, url),
		R.BackdropImageRatio, defaultMovieBackdropImagePosition, false)
}

// GetMovieImageByURL fetches an explicit image URL and uses a provider's
// optional origin-page image fallback if fetching or decoding fails.
func (e *Engine) GetMovieImageByURL(pid providerid.ProviderID, url string, ratio, pos float64, auto bool) (image.Image, error) {
	provider, err := e.GetMovieProviderByName(pid.Provider)
	if err != nil {
		return nil, err
	}
	return e.getMovieImageWithFallback(provider, pid, []string{url}, ratio, pos, auto)
}

var javDBCoverID = regexp.MustCompile(`^[a-zA-Z0-9]{2,}$`)

// Only canonical covers have equivalent, watermark-free CDN paths. The bucket
// is lowercase, but the filename is the case-sensitive JavDB movie ID.
func defaultMovieImageURLs(pid providerid.ProviderID, rawURL string) []string {
	if !strings.EqualFold(pid.Provider, "JavDB") || !javDBCoverID.MatchString(pid.ID) {
		return []string{rawURL}
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return []string{rawURL}
	}
	path := "/covers/" + strings.ToLower(pid.ID[:2]) + "/" + pid.ID + ".jpg"
	cdnPath := "/rhe951l4q" + path
	primary := "https://tp.mllsh.com" + cdnPath
	secondary := "https://tp.spfcas.com" + cdnPath
	switch {
	case strings.EqualFold(u.Host, "c0.jdbstatic.com") && u.EscapedPath() == path:
		return []string{primary, secondary, rawURL}
	case strings.EqualFold(u.Host, "tp.mllsh.com") && u.EscapedPath() == cdnPath:
		return []string{rawURL, secondary}
	case strings.EqualFold(u.Host, "tp.spfcas.com") && u.EscapedPath() == cdnPath:
		return []string{rawURL, primary}
	default:
		return []string{rawURL}
	}
}

func (e *Engine) getMovieImageWithFallback(provider mt.MovieProvider, pid providerid.ProviderID, urls []string, ratio, pos float64, auto bool) (image.Image, error) {
	var imageErr error
	for _, candidate := range urls {
		img, err := e.GetImageByURL(provider, candidate, ratio, pos, auto)
		if err == nil {
			return img, nil
		}
		imageErr = err
	}
	fallbackProvider, ok := provider.(mt.MovieImageFallbackProvider)
	if !ok || !strings.EqualFold(provider.Name(), pid.Provider) {
		return nil, imageErr
	}
	id := provider.NormalizeMovieID(pid.ID)
	if id == "" {
		return nil, imageErr
	}
	fallbackURLs, fallbackErr := fallbackProvider.GetMovieImageFallbackURLsByID(id)
	if fallbackErr != nil {
		return nil, fmt.Errorf("%w (movie image fallback failed: %v)", imageErr, fallbackErr)
	}

	seen := make(map[string]struct{}, len(urls))
	for _, tried := range urls {
		seen[strings.TrimSpace(tried)] = struct{}{}
	}
	attempts := 0
	for _, candidate := range fallbackURLs {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		if attempts == maxMovieImageFallbackAttempts {
			break
		}
		attempts++
		if img, candidateErr := e.GetImageByURL(provider, candidate, ratio, pos, auto); candidateErr == nil {
			return img, nil
		} else {
			fallbackErr = candidateErr
		}
	}
	if fallbackErr == nil {
		fallbackErr = mt.ErrImageNotFound
	}
	return nil, fmt.Errorf("%w (movie image fallback failed: %v)", imageErr, fallbackErr)
}

func (e *Engine) GetImageByURL(provider mt.Provider, url string, ratio, pos float64, auto bool) (img image.Image, err error) {
	if img, err = e.getImageByURL(provider, url); err != nil {
		return
	}
	return cropImage(img, ratio, pos, auto, auto && e.movieProviders != nil && e.IsMovieProvider(provider.Name())), nil
}

func cropImage(img image.Image, ratio, pos float64, auto, advanced bool) image.Image {
	if auto && ratio > 0 {
		if axis, found := detector.FindPrimaryFaceAxisRatio(img, ratio, advanced); found {
			pos = axis
		}
	}
	return imageutil.CropImagePosition(img, ratio, pos)
}

func (e *Engine) getImageByURL(provider mt.Provider, url string) (img image.Image, err error) {
	resp, err := e.Fetch(url, provider)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if shouldDecodeJavDBImage(provider, url) {
		img, _, err = imageutil.DecodeJavDB(resp.Body)
		return
	}
	img, _, err = imageutil.Decode(resp.Body)
	return
}

func shouldDecodeJavDBImage(provider mt.Provider, rawURL string) bool {
	if provider == nil || (provider.Name() != "JavDB" && provider.Name() != "JavDBActor") {
		return false
	}
	parsed, err := url.Parse(rawURL)
	return err == nil && (strings.EqualFold(parsed.Hostname(), "tp.spfcas.com") ||
		strings.EqualFold(parsed.Hostname(), "tp.mllsh.com"))
}

func (e *Engine) getPreferredMovieImageURLAndInfo(pid providerid.ProviderID, thumb bool) (url string, info *model.MovieInfo, err error) {
	info, err = e.GetMovieInfoByProviderID(pid, true)
	if err != nil {
		return
	}
	url = info.CoverURL
	if thumb && info.BigThumbURL != "" /* big thumb > cover */ {
		url = info.BigThumbURL
	} else if !thumb && info.BigCoverURL != "" /* big cover > cover */ {
		url = info.BigCoverURL
	}
	return
}
