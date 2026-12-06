package quickbooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ErrCDCCannotAdvance: an answer was full and gave no later time to ask
// again from, because CDCMaxResults or more objects of one entity carry the
// same last-updated time.
var ErrCDCCannotAdvance = errors.New("quickbooks: change data capture can't get past a full answer")

// ChangeDataCaptureAll is ChangeDataCapture for a period that may hold more
// changes than one answer can. It returns one response holding every
// answer it was given, so ExtractCDC and ExtractCDCEntities read it as they
// read any other.
//
// An answer holds at most CDCMaxResults objects and change data capture has
// no paging: Intuit's advice is to ask for a shorter period. The only way
// to shorten it is a later changedSince, so this asks again from the latest
// change an answer held, until an answer comes back that isn't full:
//
//  1. Every entity is asked for in one request. If the answer holds fewer
//     than CDCMaxResults objects in all, it is returned. Whether the limit
//     is for each entity or for the whole answer isn't documented; counting
//     the whole answer is safe under both readings.
//  2. Otherwise each entity is asked for alone. While an answer is full,
//     the entity is asked for again from the latest last-updated time in
//     it.
//
// paged names the entities that needed step 2's asking-again. When it is
// empty, the response is exactly what QuickBooks holds for the period. When
// it isn't, three things follow:
//
//   - An object can appear more than once. Asking again starts at the last
//     time seen, not after it, so the objects with that time come again, and
//     one changed between two requests comes in both. The later copy is the
//     newer.
//   - It relies on a full answer holding the oldest changes. In a sandbox
//     company on 2026-12-06 customers came ordered by last-updated time,
//     oldest first. A full answer itself has not been seen: this was tested
//     only against a server made to behave that way.
//   - A deleted object may be missed. An Intuit blog post says deleted
//     objects are listed after the others, not in order of time. If so, a
//     full answer can leave out a deletion older than the time asked again
//     from, and no later request returns it. A caller that must not miss a
//     deletion should treat a paged entity as needing a full comparison.
//
// It returns ErrCDCCannotAdvance when a full answer's latest time is no
// later than the time it was asked from.
func (c *CompanyClient) ChangeDataCaptureAll(ctx context.Context, changedSince time.Time, entities []EntityName, opts ...RequestOption) (resp *CDCResponse, paged []EntityName, err error) {
	first, err := c.ChangeDataCapture(ctx, changedSince, entities, opts...)
	if err != nil {
		return nil, nil, err
	}
	total := 0
	for _, name := range entities {
		n, _, err := cdcObjects(first, name)
		if err != nil {
			return nil, nil, err
		}
		total += n
	}
	if total < CDCMaxResults {
		return first, nil, nil
	}

	all := &CDCResponse{Time: first.Time}
	for _, name := range entities {
		from := changedSince
		for asks := 1; ; asks++ {
			page, err := c.ChangeDataCapture(ctx, from, []EntityName{name}, opts...)
			if err != nil {
				return nil, nil, err
			}
			all.CDCResponse = append(all.CDCResponse, page.CDCResponse...)
			n, latest, err := cdcObjects(page, name)
			if err != nil {
				return nil, nil, err
			}
			if n < CDCMaxResults {
				break
			}
			if asks == 1 {
				paged = append(paged, name)
			}
			if !latest.After(from) {
				return nil, nil, fmt.Errorf("%w: %d or more %s objects were last updated at %s",
					ErrCDCCannotAdvance, CDCMaxResults, name, from.Format(time.RFC3339))
			}
			from = latest
		}
	}
	return all, paged, nil
}

// cdcObjects counts the objects of one entity in resp, and finds the latest
// last-updated time among them.
func cdcObjects(resp *CDCResponse, name EntityName) (n int, latest time.Time, err error) {
	for _, item := range resp.CDCResponse {
		for _, qr := range item.QueryResponse {
			raw, err := qr.Entities(name)
			if err != nil {
				return 0, time.Time{}, err
			}
			if len(raw) == 0 {
				continue
			}
			var objects []MetaDataValue
			if err := json.Unmarshal(raw, &objects); err != nil {
				return 0, time.Time{}, fmt.Errorf("quickbooks: read the %s objects of a change data capture answer: %w", name, err)
			}
			n += len(objects)
			for _, o := range objects {
				if at := o.LastUpdated(); at.After(latest) {
					latest = at
				}
			}
		}
	}
	return n, latest, nil
}
