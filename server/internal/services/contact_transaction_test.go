package services

import (
	"context"
	"database/sql"
)

// Finish a competing edit immediately before the caller acquires its transaction locks.
type editBeforeTransaction struct {
	*sql.DB
	edit func()
}

func (p *editBeforeTransaction) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if p.edit != nil {
		edit := p.edit
		p.edit = nil
		edit()
	}
	return p.DB.BeginTx(ctx, opts)
}
