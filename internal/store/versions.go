package store

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/url"

	"github.com/airingursb/hum/internal/core"
)

// Deleting every stored version of a key (core.ObjectVersionDeleter), for
// hard delete (13.9): in a bucket with versioning on, Delete only adds a
// delete marker and the content stays in an older version.

var (
	_ core.ObjectVersionDeleter = (*S3Store)(nil)
	_ core.ObjectVersionDeleter = (*LevelRouter)(nil)
)

// listVersionsResult is the part of S3 ListObjectVersions this needs.
type listVersionsResult struct {
	IsTruncated         bool            `xml:"IsTruncated"`
	NextKeyMarker       string          `xml:"NextKeyMarker"`
	NextVersionIDMarker string          `xml:"NextVersionIdMarker"`
	Versions            []objectVersion `xml:"Version"`
	DeleteMarkers       []objectVersion `xml:"DeleteMarker"`
}

type objectVersion struct {
	Key       string `xml:"Key"`
	VersionID string `xml:"VersionId"`
}

// DeleteVersions removes every version and delete marker of exactly key
// (ListObjectVersions with prefix=key, then DELETE ?versionId= for each)
// and returns how many it removed. On a bucket that never had versioning
// the listing is the current object alone (version "null"), or nothing
// once Delete removed it, so calling it there is harmless.
func (s *S3Store) DeleteVersions(ctx context.Context, key string) (int, error) {
	if err := checkKey(key); err != nil {
		return 0, err
	}
	var ids []string
	keyMarker, versionMarker := "", ""
	for {
		q := url.Values{"versions": {""}, "prefix": {key}}
		if keyMarker != "" {
			q.Set("key-marker", keyMarker)
		}
		if versionMarker != "" {
			q.Set("version-id-marker", versionMarker)
		}
		var page listVersionsResult
		err := s.retry(ctx, func() error {
			resp, err := s.doQuery(ctx, http.MethodGet, "", q, nil, nil, 0)
			if err != nil {
				return err
			}
			defer drain(resp)
			if resp.StatusCode != http.StatusOK {
				return s3Error(resp, "LIST VERSIONS", key)
			}
			page = listVersionsResult{}
			return xml.NewDecoder(resp.Body).Decode(&page)
		})
		if err != nil {
			return 0, err
		}
		for _, v := range append(page.Versions, page.DeleteMarkers...) {
			if v.Key == key && v.VersionID != "" {
				ids = append(ids, v.VersionID)
			}
		}
		if !page.IsTruncated || (page.NextKeyMarker == "" && page.NextVersionIDMarker == "") {
			break
		}
		keyMarker, versionMarker = page.NextKeyMarker, page.NextVersionIDMarker
	}
	n := 0
	for _, id := range ids {
		err := s.retry(ctx, func() error {
			resp, err := s.doQuery(ctx, http.MethodDelete, key, url.Values{"versionId": {id}}, nil, nil, 0)
			if err != nil {
				return err
			}
			defer drain(resp)
			switch resp.StatusCode {
			case http.StatusNoContent, http.StatusOK, http.StatusNotFound:
				return nil
			}
			return s3Error(resp, "DELETE VERSION", key)
		})
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// DeleteVersions sends key to its level's backend; a backend without
// versions (a directory) has nothing more to delete.
func (r *LevelRouter) DeleteVersions(ctx context.Context, key string) (int, error) {
	rt, err := r.route(key)
	if err != nil {
		return 0, err
	}
	vd, ok := rt.store.(core.ObjectVersionDeleter)
	if !ok {
		return 0, nil
	}
	return vd.DeleteVersions(ctx, rt.key(key))
}
