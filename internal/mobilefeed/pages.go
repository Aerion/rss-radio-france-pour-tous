package mobilefeed

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
	"github.com/jackc/pgx/v5"
)

type listing struct {
	mobileprovider.Page
	at time.Time
}

// The scheduler serializes changes to a show's cursor chain. Only local writes
// use transactions. Saved cursors let deep requests resume after a worker turn.
func (e *Engine) listing(ctx context.Context, k pageKey, show mobileprovider.Show) (listing, bool, error) {
	var result listing
	var index int
	var cursor, next string
	var at time.Time
	err := e.pool.QueryRow(ctx, `SELECT page,cursor_in,cursor_next,ids,listed_at FROM mobile_page
 WHERE show_id=$1 AND page<=$2 AND list_valid ORDER BY page DESC LIMIT 1`, k.id, k.page).Scan(&index, &cursor, &next, &result.IDs, &at)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return result, false, err
	}
	if err == nil {
		result.Next, result.at = next, at
		if time.Since(at) < e.pageTTL(pageKey{k.id, index}) {
			if index == k.page {
				return result, false, nil
			}
			if next == "" {
				return listing{}, true, nil
			}
		}
		if index < k.page && next != "" {
			index++
			cursor = next
		}
	}
	for range 5 {
		list, err := e.api.Page(ctx, k.id, cursor)
		if err != nil {
			return result, false, err
		}
		if list.IDs == nil || (len(list.IDs) == 0 && list.Next != "") {
			return result, false, errors.New("empty episode listing")
		}
		result, err = e.saveList(ctx, pageKey{k.id, index}, cursor, list, show)
		if err != nil {
			return result, false, err
		}
		if index == k.page {
			return result, false, nil
		}
		if list.Next == "" {
			return listing{}, true, nil
		}
		index++
		cursor = list.Next
	}
	return result, false, errMore
}

func (e *Engine) saveList(ctx context.Context, k pageKey, cursor string, list mobileprovider.Page, show mobileprovider.Show) (listing, error) {
	result := listing{Page: list}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	if list.Next != "" {
		var cycle bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM mobile_page WHERE show_id=$1 AND page<$2 AND list_valid AND cursor_in=$3)`, k.id, k.page, list.Next).Scan(&cycle); err != nil {
			return result, err
		}
		if cycle || list.Next == cursor {
			return result, errors.New("cyclic SAPIK continuation")
		}
	}
	var ids []string
	var next string
	err = tx.QueryRow(ctx, "SELECT ids,cursor_next FROM mobile_page WHERE show_id=$1 AND page=$2", k.id, k.page).Scan(&ids, &next)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return result, err
	}
	if !slices.Equal(ids, list.IDs) || next != list.Next {
		if _, err = tx.Exec(ctx, "UPDATE mobile_page SET list_valid=false WHERE show_id=$1 AND page>$2 AND list_valid", k.id, k.page); err != nil {
			return result, err
		}
	}
	if list.Next == "" {
		empty, err := render(show, nil, "")
		if err != nil {
			return result, err
		}
		if _, err = tx.Exec(ctx, `UPDATE mobile_page SET body=$3,title=$4,list_valid=false,rendered_at=now()
   WHERE show_id=$1 AND page>$2 AND body<>'' AND body<>$3`, k.id, k.page, empty, show.Title); err != nil {
			return result, err
		}
	}
	err = tx.QueryRow(ctx, `INSERT INTO mobile_page(show_id,page,cursor_in,cursor_next,ids,listed_at) VALUES ($1,$2,$3,$4,$5,clock_timestamp())
 ON CONFLICT(show_id,page) DO UPDATE SET cursor_in=excluded.cursor_in,cursor_next=excluded.cursor_next,ids=excluded.ids,listed_at=excluded.listed_at,list_valid=true RETURNING listed_at`, k.id, k.page, cursor, list.Next, list.IDs).Scan(&result.at)
	if err != nil {
		return result, err
	}
	return result, tx.Commit(ctx)
}

func (e *Engine) channel(ctx context.Context, id string) (mobileprovider.Show, error) {
	var show mobileprovider.Show
	var checked time.Time
	var retryAt *time.Time
	err := e.pool.QueryRow(ctx, "SELECT details,checked_at,retry_at FROM mobile_channel WHERE show_id=$1", id).Scan(&show, &checked, &retryAt)
	if err == nil && ((retryAt != nil && time.Now().Before(*retryAt)) || time.Since(checked) < jitter("channel/"+id, 7*24*time.Hour, 12*time.Hour)) {
		return show, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return show, err
	}
	updated, err := e.api.Show(ctx, id)
	if err != nil {
		if show.Title != "" && !errors.Is(err, mobileprovider.ErrShowMissing) && ctx.Err() == nil {
			_, dbErr := e.pool.Exec(ctx, `UPDATE mobile_channel SET retry_at=now()+interval '5 minutes' WHERE show_id=$1`, id)
			return show, dbErr
		}
		return show, err
	}
	show = updated
	_, err = e.pool.Exec(ctx, `INSERT INTO mobile_channel(show_id,details,checked_at) VALUES($1,$2,now()) ON CONFLICT(show_id) DO UPDATE SET details=excluded.details,checked_at=excluded.checked_at,retry_at=NULL`, id, show)
	return show, err
}
