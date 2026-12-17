package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func formatLabelsTextForSearch(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	return strings.Join(labels, " ")
}

func decodeLabelsForSearch(labelsJSON string) []string {
	normalized := normalizeLegacyLabelsJSON(labelsJSON)
	var labels []string
	if err := json.Unmarshal([]byte(normalized), &labels); err != nil {
		return nil
	}
	return labels
}

// buildFTS5PhraseMatchExpr encodes >=3-rune terms as literal double-quoted FTS5 phrases joined
// by implicit AND, escaping any internal quotes as "" so FTS5 operators (AND/OR/NOT/NEAR/*/-/col:)
// are always treated strictly as plain literal substrings.
func buildFTS5PhraseMatchExpr(terms []string) string {
	if len(terms) == 0 {
		return ""
	}
	parts := make([]string, 0, len(terms))
	for _, term := range terms {
		escaped := strings.ReplaceAll(term, `"`, `""`)
		parts = append(parts, `"`+escaped+`"`)
	}
	return strings.Join(parts, " ")
}

// upsertEntitySearchIndexTx inserts or updates the 1:1 entity_search_docs + entity_search_fts
// index entry for entityID inside the caller's BEGIN IMMEDIATE transaction.
func upsertEntitySearchIndexTx(
	ctx context.Context,
	conn *sql.Conn,
	entityID string,
	title string,
	content string,
	summary string,
	labels []string,
) error {
	labelsText := formatLabelsTextForSearch(labels)

	var docID int64
	err := conn.QueryRowContext(
		ctx,
		"SELECT doc_id FROM entity_search_docs WHERE entity_id = ?",
		entityID,
	).Scan(&docID)
	if errors.Is(err, sql.ErrNoRows) {
		res, insErr := conn.ExecContext(
			ctx,
			"INSERT INTO entity_search_docs (entity_id, labels_text) VALUES (?, ?)",
			entityID,
			labelsText,
		)
		if insErr != nil {
			return fmt.Errorf("insert entity_search_docs for %q: %w", entityID, insErr)
		}
		docID, insErr = res.LastInsertId()
		if insErr != nil {
			return fmt.Errorf("read doc_id for %q: %w", entityID, insErr)
		}
		if _, ftsErr := conn.ExecContext(
			ctx,
			"INSERT INTO entity_search_fts (rowid, title, content, summary, labels_text) VALUES (?, ?, ?, ?, ?)",
			docID,
			title,
			content,
			summary,
			labelsText,
		); ftsErr != nil {
			return fmt.Errorf("insert entity_search_fts for %q (doc_id=%d): %w", entityID, docID, ftsErr)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("lookup entity_search_docs for %q: %w", entityID, err)
	}

	if _, err := conn.ExecContext(
		ctx,
		"UPDATE entity_search_docs SET labels_text = ? WHERE doc_id = ?",
		labelsText,
		docID,
	); err != nil {
		return fmt.Errorf("update entity_search_docs for %q (doc_id=%d): %w", entityID, docID, err)
	}
	if _, err := conn.ExecContext(
		ctx,
		"DELETE FROM entity_search_fts WHERE rowid = ?",
		docID,
	); err != nil {
		return fmt.Errorf("delete old entity_search_fts for %q (doc_id=%d): %w", entityID, docID, err)
	}
	if _, err := conn.ExecContext(
		ctx,
		"INSERT INTO entity_search_fts (rowid, title, content, summary, labels_text) VALUES (?, ?, ?, ?, ?)",
		docID,
		title,
		content,
		summary,
		labelsText,
	); err != nil {
		return fmt.Errorf("reinsert entity_search_fts for %q (doc_id=%d): %w", entityID, docID, err)
	}
	return nil
}

func deleteEntitySearchIndexTx(ctx context.Context, conn *sql.Conn, entityID string) error {
	var docID int64
	err := conn.QueryRowContext(
		ctx,
		"SELECT doc_id FROM entity_search_docs WHERE entity_id = ?",
		entityID,
	).Scan(&docID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lookup entity_search_docs before delete for %q: %w", entityID, err)
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM entity_search_fts WHERE rowid = ?", docID); err != nil {
		return fmt.Errorf("delete entity_search_fts for %q (doc_id=%d): %w", entityID, docID, err)
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM entity_search_docs WHERE doc_id = ?", docID); err != nil {
		return fmt.Errorf("delete entity_search_docs for %q (doc_id=%d): %w", entityID, docID, err)
	}
	return nil
}

const maxSQLiteInChunkSize = 500

func deleteEntitySearchIndexBatchTx(ctx context.Context, conn *sql.Conn, entityIDs []string) error {
	if len(entityIDs) == 0 {
		return nil
	}
	var docIDs []int64
	for start := 0; start < len(entityIDs); start += maxSQLiteInChunkSize {
		end := min(start+maxSQLiteInChunkSize, len(entityIDs))
		placeholders, args := buildInPlaceholders(entityIDs[start:end])
		rows, err := conn.QueryContext(
			ctx,
			"SELECT doc_id FROM entity_search_docs WHERE entity_id IN ("+placeholders+")",
			args...,
		)
		if err != nil {
			return fmt.Errorf("query entity_search_docs doc_ids for batch delete: %w", err)
		}
		for rows.Next() {
			var docID int64
			if err := rows.Scan(&docID); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan doc_id for batch delete: %w", err)
			}
			docIDs = append(docIDs, docID)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate doc_ids for batch delete: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close doc_ids rows for batch delete: %w", err)
		}
	}
	if len(docIDs) == 0 {
		return nil
	}

	for start := 0; start < len(docIDs); start += maxSQLiteInChunkSize {
		end := min(start+maxSQLiteInChunkSize, len(docIDs))
		chunk := docIDs[start:end]
		docPlaceholders := make([]string, len(chunk))
		docArgs := make([]any, len(chunk))
		for i, id := range chunk {
			docPlaceholders[i] = "?"
			docArgs[i] = id
		}
		inClause := strings.Join(docPlaceholders, ", ")
		if _, err := conn.ExecContext(
			ctx,
			"DELETE FROM entity_search_fts WHERE rowid IN ("+inClause+")",
			docArgs...,
		); err != nil {
			return fmt.Errorf("batch delete entity_search_fts: %w", err)
		}
		if _, err := conn.ExecContext(
			ctx,
			"DELETE FROM entity_search_docs WHERE doc_id IN ("+inClause+")",
			docArgs...,
		); err != nil {
			return fmt.Errorf("batch delete entity_search_docs: %w", err)
		}
	}
	return nil
}

func buildInPlaceholders(ids []string) (string, []any) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	return strings.Join(placeholders, ", "), args
}
