package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/galq/blackflame/internal/config"
)

// UpsertDiscovered writes normalized discovery results into the runtime items
// table. Items edited by a user are marked as overrides and are not overwritten.
// Missing items are removed unless their external ID starts with one of
// keepPrefixes. It reports whether any rows were inserted, actually updated, or
// deleted.
func UpsertDiscovered(ctx context.Context, db *sql.DB, source string, items []config.DiscoveredItem, keepPrefixes ...string) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin discovery upsert: %w", err)
	}
	defer tx.Rollback()

	changed := false
	var boardID int64
	seen := make([]string, 0, len(items))
	for _, item := range items {
		if item.ExternalID == "" || item.URL == "" {
			continue
		}
		if boardID == 0 {
			boardID, err = ensureHomeBoard(ctx, tx)
			if err != nil {
				return false, err
			}
		}
		group := strings.TrimSpace(item.Group)
		if group == "" {
			group = "Discovered"
		}
		sectionID, err := ensureSection(ctx, tx, boardID, group)
		if err != nil {
			return false, err
		}

		adopted, err := adoptLegacyItem(ctx, tx, source, item)
		if err != nil {
			return false, err
		}
		if adopted {
			changed = true
		}

		var (
			existingID        int64
			overridden        int
			existingBoardID   int64
			existingSectionID sql.NullInt64
			existingName      string
			existingURL       string
			existingIcon      string
			existingHidden    int
			existingGroup     string
		)
		err = tx.QueryRowContext(ctx, `
			SELECT id, is_override, board_id, section_id, name, url, icon, is_hidden, group_name
			FROM items
			WHERE source = ? AND external_id = ?`, source, item.ExternalID).Scan(
			&existingID, &overridden, &existingBoardID, &existingSectionID,
			&existingName, &existingURL, &existingIcon, &existingHidden, &existingGroup,
		)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO items(
					board_id, section_id, kind, name, url, icon, description,
					is_public, is_pinned, is_hidden, check_enabled, source,
					external_id, group_name, is_override, sort_order
				) VALUES (?, ?, 'app', ?, ?, ?, '', 1, 0, ?, 1, ?, ?, ?, 0,
					COALESCE((SELECT MAX(sort_order) FROM items WHERE section_id = ?), -1) + 1)`,
				boardID, sectionID, item.Name, item.URL, item.Icon, boolInt(item.Hidden),
				source, item.ExternalID, group, sectionID,
			); err != nil {
				return false, fmt.Errorf("insert discovered item %s: %w", item.ExternalID, err)
			}
			changed = true
		case err != nil:
			return false, fmt.Errorf("lookup discovered item %s: %w", item.ExternalID, err)
		case overridden == 1:
			// Preserve the user's edits; only refresh the group label.
			if existingGroup != group {
				if _, err := tx.ExecContext(ctx, `UPDATE items SET group_name = ? WHERE id = ?`, group, existingID); err != nil {
					return false, fmt.Errorf("refresh discovered item group: %w", err)
				}
				changed = true
			}
		default:
			if existingBoardID != boardID ||
				!existingSectionID.Valid || existingSectionID.Int64 != sectionID ||
				existingName != item.Name || existingURL != item.URL ||
				existingIcon != item.Icon || existingHidden != boolInt(item.Hidden) ||
				existingGroup != group {
				// Moving an item into a different section must also move it to
				// the end of that section; keeping the old sort_order collides
				// with the target section's ordering.
				if _, err := tx.ExecContext(ctx, `
					UPDATE items SET
						board_id = ?, section_id = ?, name = ?, url = ?, icon = ?,
						is_hidden = ?, group_name = ?,
						sort_order = CASE
							WHEN section_id = ? THEN items.sort_order
							ELSE COALESCE((SELECT MAX(sort_order) FROM items WHERE section_id = ?), -1) + 1
						END,
						updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
					WHERE id = ?`,
					boardID, sectionID, item.Name, item.URL, item.Icon, boolInt(item.Hidden), group,
					sectionID, sectionID, existingID,
				); err != nil {
					return false, fmt.Errorf("update discovered item %s: %w", item.ExternalID, err)
				}
				changed = true
			}
		}
		seen = append(seen, item.ExternalID)
	}

	staleChanged, err := deleteStaleDiscovered(ctx, tx, source, seen, keepPrefixes)
	if err != nil {
		return false, err
	}
	if staleChanged {
		changed = true
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit discovery upsert: %w", err)
	}
	return changed, nil
}

// adoptLegacyItem moves a row stored under an item's previous external ID to
// its current one, so a changed ID scheme keeps the user's edits and visibility.
// When both rows exist, the user's edited row wins over an unedited duplicate.
func adoptLegacyItem(ctx context.Context, tx *sql.Tx, source string, item config.DiscoveredItem) (bool, error) {
	if item.LegacyExternalID == "" || item.LegacyExternalID == item.ExternalID {
		return false, nil
	}
	lookup := func(externalID string) (id int64, overridden bool, err error) {
		err = tx.QueryRowContext(ctx, `
			SELECT id, is_override FROM items
			WHERE source = ? AND external_id = ?`, source, externalID).Scan(&id, &overridden)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		if err != nil {
			return 0, false, fmt.Errorf("lookup discovered item %s: %w", externalID, err)
		}
		return id, overridden, nil
	}
	legacyID, legacyOverridden, err := lookup(item.LegacyExternalID)
	if err != nil || legacyID == 0 {
		return false, err
	}
	currentID, currentOverridden, err := lookup(item.ExternalID)
	if err != nil {
		return false, err
	}
	if currentID != 0 {
		if !legacyOverridden || currentOverridden {
			// Nothing to rescue, or the user edited both; an unedited legacy
			// row is removed by the regular stale cleanup.
			return false, nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, currentID); err != nil {
			return false, fmt.Errorf("replace duplicate discovered item %s: %w", item.ExternalID, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE items SET external_id = ? WHERE id = ?`, item.ExternalID, legacyID); err != nil {
		return false, fmt.Errorf("adopt discovered item %s: %w", item.ExternalID, err)
	}
	return true, nil
}

func ensureHomeBoard(ctx context.Context, tx *sql.Tx) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM boards WHERE slug = 'home'`).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("find home board: %w", err)
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO boards(slug, name, is_public, sort_order) VALUES ('home', 'Home', 1, 0)`)
	if err != nil {
		return 0, fmt.Errorf("create home board: %w", err)
	}
	return result.LastInsertId()
}

func ensureSection(ctx context.Context, tx *sql.Tx, boardID int64, name string) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM sections WHERE board_id = ? AND name = ?`, boardID, name).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("find section %s: %w", name, err)
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO sections(board_id, name, is_public, sort_order)
		VALUES (?, ?, 1, COALESCE((SELECT MAX(sort_order) FROM sections WHERE board_id = ?), -1) + 1)`,
		boardID, name, boardID)
	if err != nil {
		return 0, fmt.Errorf("create section %s: %w", name, err)
	}
	return result.LastInsertId()
}

func deleteStaleDiscovered(ctx context.Context, tx *sql.Tx, source string, seen, keepPrefixes []string) (bool, error) {
	query := `DELETE FROM items WHERE source = ? AND is_override = 0`
	args := make([]any, 0, len(seen)+2*len(keepPrefixes)+1)
	args = append(args, source)
	if len(seen) > 0 {
		placeholders := make([]string, len(seen))
		for i, id := range seen {
			placeholders[i] = "?"
			args = append(args, id)
		}
		query += fmt.Sprintf(` AND external_id NOT IN (%s)`, strings.Join(placeholders, ","))
	}
	for _, prefix := range keepPrefixes {
		query += ` AND substr(external_id, 1, length(?)) <> ?`
		args = append(args, prefix, prefix)
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}

	// Status keys for discovered items are "discovered:<source>:<externalID>".
	// Drop snapshots for keys this source no longer has items for, while
	// leaving overrides, other discovery sources, manual items and YAML keys
	// untouched.
	prefix := "discovered:" + source + ":"
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM status_latest
		WHERE substr(item_key, 1, length(?)) = ?
		  AND item_key NOT IN (
			SELECT 'discovered:' || source || ':' || external_id
			FROM items
			WHERE source = ? AND external_id IS NOT NULL AND external_id <> ''
		  )`, prefix, prefix, source); err != nil {
		return false, err
	}
	return affected > 0, nil
}

// LoadDiscoveredItems returns runtime discovery items for GitOps mode merging.
func LoadDiscoveredItems(ctx context.Context, db *sql.DB) ([]config.Item, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, kind, name, url, icon, description, is_public, is_pinned,
		       is_hidden, check_enabled, source, external_id, group_name,
		       is_override, config_json, sort_order
		FROM items
		WHERE source <> 'manual'
		ORDER BY group_name, sort_order, id`)
	if err != nil {
		return nil, fmt.Errorf("query discovered items: %w", err)
	}
	defer rows.Close()

	var items []config.Item
	for rows.Next() {
		var (
			id           int64
			kind         string
			name         string
			url          string
			icon         string
			description  string
			isPublic     int
			isPinned     int
			isHidden     int
			checkEnabled int
			source       string
			externalID   sql.NullString
			group        string
			isOverride   int
			configJSON   sql.NullString
			sortOrder    int
		)
		if err := rows.Scan(
			&id, &kind, &name, &url, &icon, &description, &isPublic, &isPinned,
			&isHidden, &checkEnabled, &source, &externalID, &group,
			&isOverride, &configJSON, &sortOrder,
		); err != nil {
			return nil, fmt.Errorf("scan discovered item: %w", err)
		}
		item := config.Item{
			ID:           id,
			Kind:         kind,
			Name:         name,
			URL:          url,
			Icon:         icon,
			Description:  description,
			Public:       config.Bool(isPublic == 1),
			Pinned:       isPinned == 1,
			Hidden:       isHidden == 1,
			CheckEnabled: config.Bool(checkEnabled == 1),
			Source:       source,
			ExternalID:   externalID.String,
			Group:        group,
			Override:     isOverride == 1,
			SortOrder:    sortOrder,
		}
		if configJSON.Valid && configJSON.String != "" {
			if err := json.Unmarshal([]byte(configJSON.String), &item.Config); err != nil {
				return nil, fmt.Errorf("decode discovered item config: %w", err)
			}
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate discovered items: %w", err)
	}
	return items, nil
}

// MergeDiscovered returns a copy of base with runtime discovery items appended
// under a synthetic "discovered" board. Used by GitOps mode.
func MergeDiscovered(base *config.Config, items []config.Item) *config.Config {
	if base == nil || len(items) == 0 {
		return base
	}
	out := *base
	out.Boards = append([]config.Board(nil), base.Boards...)

	boardIndex := -1
	for i := range out.Boards {
		if out.Boards[i].Slug == "discovered" {
			boardIndex = i
			break
		}
	}
	if boardIndex == -1 {
		out.Boards = append(out.Boards, config.Board{
			Slug:   "discovered",
			Name:   "Discovered",
			Public: config.Bool(true),
		})
		boardIndex = len(out.Boards) - 1
	}
	board := out.Boards[boardIndex]
	board.Sections = make([]config.Section, len(out.Boards[boardIndex].Sections))
	for i, section := range out.Boards[boardIndex].Sections {
		board.Sections[i] = section
		board.Sections[i].Items = append([]config.Item(nil), section.Items...)
	}
	out.Boards[boardIndex] = board

	existingKeys := map[string]struct{}{}
	for _, existingBoard := range out.Boards {
		for _, section := range existingBoard.Sections {
			for _, item := range section.Items {
				existingKeys[item.Key(existingBoard.Slug)] = struct{}{}
			}
		}
	}

	for _, item := range items {
		key := item.Key(board.Slug)
		if _, exists := existingKeys[key]; exists {
			continue
		}
		group := strings.TrimSpace(item.Group)
		if group == "" {
			group = "Discovered"
		}
		sectionIndex := -1
		for i := range board.Sections {
			if board.Sections[i].Name == group {
				sectionIndex = i
				break
			}
		}
		if sectionIndex == -1 {
			board.Sections = append(board.Sections, config.Section{
				Name:   group,
				Public: config.Bool(true),
			})
			sectionIndex = len(board.Sections) - 1
		}
		board.Sections[sectionIndex].Items = append(board.Sections[sectionIndex].Items, item)
		existingKeys[key] = struct{}{}
	}
	out.Boards[boardIndex] = board
	return &out
}
