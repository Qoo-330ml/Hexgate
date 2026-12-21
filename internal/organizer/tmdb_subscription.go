package organizer

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// TMDBDiscoverItem is a lightweight search result card for subscription discovery.
type TMDBDiscoverItem struct {
	Kind             string   `json:"kind"` // "movie" | "tv"
	TMDBID           int      `json:"tmdb_id"`
	Title            string   `json:"title"`
	OriginalTitle    string   `json:"original_title"`
	Year             int      `json:"year"`
	ReleaseDate      string   `json:"release_date"`
	Overview         string   `json:"overview"`
	PosterPath       string   `json:"poster_path"`
	BackdropPath     string   `json:"backdrop_path"`
	OriginalLanguage string   `json:"original_language"`
	OriginCountries  []string `json:"origin_countries"`
	GenreIDs         []int    `json:"genre_ids"`
	VoteAverage      float64  `json:"vote_average"`
	Popularity       float64  `json:"popularity"`
}

// TMDBSubscriptionEpisode describes a single episode in a season.
type TMDBSubscriptionEpisode struct {
	Number  int    `json:"number"`
	Name    string `json:"name"`
	AirDate string `json:"air_date"`
}

// TMDBSubscriptionSeason describes a season with its episode schedule.
type TMDBSubscriptionSeason struct {
	SeasonNumber int                       `json:"season_number"`
	Name         string                    `json:"name"`
	AirDate      string                    `json:"air_date"`
	EpisodeCount int                       `json:"episode_count"`
	Episodes     []TMDBSubscriptionEpisode `json:"episodes"`
}

// TMDBSubscriptionDetails is the minimal identity + schedule closure fetched from TMDB.
type TMDBSubscriptionDetails struct {
	Kind             string                   `json:"kind"`
	TMDBID           int                      `json:"tmdb_id"`
	IMDbID           string                   `json:"imdb_id"`
	Title            string                   `json:"title"`
	OriginalTitle    string                   `json:"original_title"`
	Year             int                      `json:"year"`
	OriginalLanguage string                   `json:"original_language"`
	OriginCountries  []string                 `json:"origin_countries"`
	GenreIDs         []int                    `json:"genre_ids"`
	Studios          []string                 `json:"studios"`
	Aliases          []string                 `json:"aliases"`
	Status           string                   `json:"status"`
	ReleaseDate      string                   `json:"release_date"`
	PosterPath       string                   `json:"poster_path"`
	BackdropPath     string                   `json:"backdrop_path"`
	Seasons          []TMDBSubscriptionSeason `json:"seasons"`
}

// DiscoverSearch searches TMDB (movie, tv, or multi) and returns display-ready cards.
func (c *TMDBClient) DiscoverSearch(ctx context.Context, kind, query string, year int) ([]TMDBDiscoverItem, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("tmdb api key is empty")
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("empty query")
	}
	endpoint := "/3/search/multi"
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "movie":
		endpoint = "/3/search/movie"
	case "tv":
		endpoint = "/3/search/tv"
	}

	q := url.Values{}
	q.Set("api_key", c.apiKey)
	q.Set("query", query)
	q.Set("language", c.language)
	q.Set("include_adult", "false")
	if year > 0 {
		if kind == "movie" {
			q.Set("year", strconv.Itoa(year))
		} else if kind == "tv" {
			q.Set("first_air_date_year", strconv.Itoa(year))
		}
	}

	var decoded struct {
		Results []struct {
			ID               int      `json:"id"`
			MediaType        string   `json:"media_type"`
			Title            string   `json:"title"`
			Name             string   `json:"name"`
			OriginalTitle    string   `json:"original_title"`
			OriginalName     string   `json:"original_name"`
			ReleaseDate      string   `json:"release_date"`
			FirstAirDate     string   `json:"first_air_date"`
			Overview         string   `json:"overview"`
			PosterPath       string   `json:"poster_path"`
			BackdropPath     string   `json:"backdrop_path"`
			OriginalLanguage string   `json:"original_language"`
			OriginCountry    []string `json:"origin_country"`
			GenreIDs         []int    `json:"genre_ids"`
			VoteAverage      float64  `json:"vote_average"`
			Popularity       float64  `json:"popularity"`
		} `json:"results"`
	}
	if err := c.doRequest(ctx, endpoint+"?"+q.Encode(), &decoded); err != nil {
		return nil, err
	}

	out := make([]TMDBDiscoverItem, 0, len(decoded.Results))
	for _, r := range decoded.Results {
		itemKind := kind
		if itemKind == "" || itemKind == "all" || itemKind == "multi" {
			itemKind = r.MediaType
		}
		if itemKind != "movie" && itemKind != "tv" {
			continue
		}
		item := TMDBDiscoverItem{
			Kind:             itemKind,
			TMDBID:           r.ID,
			Overview:         r.Overview,
			PosterPath:       r.PosterPath,
			BackdropPath:     r.BackdropPath,
			OriginalLanguage: r.OriginalLanguage,
			OriginCountries:  r.OriginCountry,
			GenreIDs:         r.GenreIDs,
			VoteAverage:      r.VoteAverage,
			Popularity:       r.Popularity,
		}
		if itemKind == "movie" {
			item.Title = strings.TrimSpace(r.Title)
			item.OriginalTitle = strings.TrimSpace(r.OriginalTitle)
			item.ReleaseDate = r.ReleaseDate
			item.Year = parseYear(r.ReleaseDate)
		} else {
			item.Title = strings.TrimSpace(r.Name)
			item.OriginalTitle = strings.TrimSpace(r.OriginalName)
			item.ReleaseDate = r.FirstAirDate
			item.Year = parseYear(r.FirstAirDate)
		}
		if item.Title == "" {
			item.Title = item.OriginalTitle
		}
		out = append(out, item)
	}
	return out, nil
}

// FetchSubscriptionDetails loads TMDB details, external IDs, alternative titles, translations, and TV season episodes.
func (c *TMDBClient) FetchSubscriptionDetails(ctx context.Context, kind string, tmdbID int) (*TMDBSubscriptionDetails, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("tmdb api key is empty")
	}
	if kind != "movie" && kind != "tv" {
		return nil, fmt.Errorf("unsupported media kind: %s", kind)
	}
	if tmdbID <= 0 {
		return nil, fmt.Errorf("invalid tmdb id")
	}

	q := url.Values{}
	q.Set("api_key", c.apiKey)
	q.Set("language", c.language)
	q.Set("append_to_response", "external_ids,alternative_titles,translations")

	var raw struct {
		ID                  int      `json:"id"`
		Title               string   `json:"title"`
		Name                string   `json:"name"`
		OriginalTitle       string   `json:"original_title"`
		OriginalName        string   `json:"original_name"`
		OriginalLanguage    string   `json:"original_language"`
		Status              string   `json:"status"`
		ReleaseDate         string   `json:"release_date"`
		FirstAirDate        string   `json:"first_air_date"`
		PosterPath          string   `json:"poster_path"`
		BackdropPath        string   `json:"backdrop_path"`
		OriginCountry       []string `json:"origin_country"`
		ProductionCountries []struct {
			ISO string `json:"iso_3166_1"`
		} `json:"production_countries"`
		ProductionCompanies []struct {
			Name string `json:"name"`
		} `json:"production_companies"`
		Networks []struct {
			Name string `json:"name"`
		} `json:"networks"`
		Genres []struct {
			ID int `json:"id"`
		} `json:"genres"`
		ExternalIDs struct {
			IMDbID string `json:"imdb_id"`
		} `json:"external_ids"`
		AlternativeTitles struct {
			Titles []struct {
				ISO   string `json:"iso_3166_1"`
				Title string `json:"title"`
			} `json:"titles"`
			Results []struct {
				ISO   string `json:"iso_3166_1"`
				Title string `json:"title"`
			} `json:"results"`
		} `json:"alternative_titles"`
		Translations struct {
			Translations []struct {
				ISO639  string `json:"iso_639_1"`
				ISO3166 string `json:"iso_3166_1"`
				Data    struct {
					Title string `json:"title"`
					Name  string `json:"name"`
				} `json:"data"`
			} `json:"translations"`
		} `json:"translations"`
		Seasons []struct {
			SeasonNumber int    `json:"season_number"`
			Name         string `json:"name"`
			AirDate      string `json:"air_date"`
			EpisodeCount int    `json:"episode_count"`
		} `json:"seasons"`
	}

	if err := c.doRequest(ctx, fmt.Sprintf("/3/%s/%d?%s", kind, tmdbID, q.Encode()), &raw); err != nil {
		return nil, err
	}

	det := &TMDBSubscriptionDetails{
		Kind:             kind,
		TMDBID:           raw.ID,
		IMDbID:           strings.TrimSpace(raw.ExternalIDs.IMDbID),
		OriginalLanguage: strings.TrimSpace(raw.OriginalLanguage),
		Status:           strings.TrimSpace(raw.Status),
		PosterPath:       raw.PosterPath,
		BackdropPath:     raw.BackdropPath,
	}
	if kind == "movie" {
		det.Title = strings.TrimSpace(raw.Title)
		det.OriginalTitle = strings.TrimSpace(raw.OriginalTitle)
		det.ReleaseDate = raw.ReleaseDate
		det.Year = parseYear(raw.ReleaseDate)
	} else {
		det.Title = strings.TrimSpace(raw.Name)
		det.OriginalTitle = strings.TrimSpace(raw.OriginalName)
		det.ReleaseDate = raw.FirstAirDate
		det.Year = parseYear(raw.FirstAirDate)
	}
	if det.Title == "" {
		det.Title = det.OriginalTitle
	}

	countries := append([]string{}, raw.OriginCountry...)
	for _, pc := range raw.ProductionCountries {
		if pc.ISO != "" {
			countries = append(countries, pc.ISO)
		}
	}
	det.OriginCountries = cleanStringValues(countries)

	for _, g := range raw.Genres {
		if g.ID > 0 {
			det.GenreIDs = append(det.GenreIDs, g.ID)
		}
	}

	var studios []string
	for _, n := range raw.Networks {
		studios = append(studios, n.Name)
	}
	for _, p := range raw.ProductionCompanies {
		studios = append(studios, p.Name)
	}
	det.Studios = cleanStringValues(studios)

	// Collect raw aliases from CN/HK/TW/SG/US/GB alternative titles and zh/en translations.
	var aliases []string
	aliases = append(aliases, det.Title, det.OriginalTitle)
	for _, at := range raw.AlternativeTitles.Titles {
		if tmdbSubscriptionAllowedRegions[strings.ToUpper(at.ISO)] {
			aliases = append(aliases, at.Title)
		}
	}
	for _, at := range raw.AlternativeTitles.Results {
		if tmdbSubscriptionAllowedRegions[strings.ToUpper(at.ISO)] {
			aliases = append(aliases, at.Title)
		}
	}
	for _, tr := range raw.Translations.Translations {
		lang := strings.ToLower(tr.ISO639)
		if lang == "zh" || lang == "en" {
			aliases = append(aliases, tr.Data.Title, tr.Data.Name)
		}
	}
	det.Aliases = cleanStringValues(aliases)

	if kind == "tv" {
		for _, s := range raw.Seasons {
			if s.SeasonNumber < 0 {
				continue
			}
			if s.SeasonNumber == 0 && s.EpisodeCount <= 0 {
				continue
			}
			det.Seasons = append(det.Seasons, TMDBSubscriptionSeason{
				SeasonNumber: s.SeasonNumber,
				Name:         strings.TrimSpace(s.Name),
				AirDate:      s.AirDate,
				EpisodeCount: s.EpisodeCount,
			})
		}
		if len(det.Seasons) == 1 {
			if eps, err := c.fetchSeasonEpisodes(ctx, tmdbID, det.Seasons[0].SeasonNumber); err == nil && len(eps) > 0 {
				det.Seasons[0].Episodes = eps
				if len(eps) > det.Seasons[0].EpisodeCount {
					det.Seasons[0].EpisodeCount = len(eps)
				}
			}
		} else if len(det.Seasons) > 1 {
			const maxSeasonConcurrency = 5
			workers := maxSeasonConcurrency
			if len(det.Seasons) < workers {
				workers = len(det.Seasons)
			}
			sem := make(chan struct{}, workers)
			var wg sync.WaitGroup
			for i := range det.Seasons {
				if ctx.Err() != nil {
					break
				}
				idx := i
				seasonNum := det.Seasons[idx].SeasonNumber
				wg.Add(1)
				go func() {
					defer wg.Done()
					select {
					case sem <- struct{}{}:
						defer func() { <-sem }()
					case <-ctx.Done():
						return
					}
					if eps, err := c.fetchSeasonEpisodes(ctx, tmdbID, seasonNum); err == nil && len(eps) > 0 {
						det.Seasons[idx].Episodes = eps
						if len(eps) > det.Seasons[idx].EpisodeCount {
							det.Seasons[idx].EpisodeCount = len(eps)
						}
					}
				}()
			}
			wg.Wait()
		}
	}

	return det, nil
}

var tmdbSubscriptionAllowedRegions = map[string]bool{
	"CN": true, "HK": true, "TW": true, "SG": true,
	"US": true, "GB": true, "JP": true, "KR": true,
}

func (c *TMDBClient) fetchSeasonEpisodes(ctx context.Context, tmdbID, seasonNumber int) ([]TMDBSubscriptionEpisode, error) {
	summaries, err := c.GetSeasonEpisodes(ctx, tmdbID, seasonNumber)
	if err != nil {
		return nil, err
	}
	eps := make([]TMDBSubscriptionEpisode, 0, len(summaries))
	for _, e := range summaries {
		if e.Number <= 0 {
			continue
		}
		eps = append(eps, TMDBSubscriptionEpisode{
			Number:  e.Number,
			Name:    e.Name,
			AirDate: e.AirDate,
		})
	}
	return eps, nil
}
