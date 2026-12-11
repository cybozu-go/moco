package bkop

import (
	"context"
	"fmt"
)

func (o operator) GetServerStatus(ctx context.Context, st *ServerStatus) error {
	bls := &showBinaryLogStatus{}
	if err := o.db.GetContext(ctx, bls, `SHOW BINARY LOG STATUS`); err != nil {
		return fmt.Errorf("failed to show binary log status: %w", err)
	}
	if err := o.db.GetContext(ctx, st, `SELECT @@super_read_only, @@server_uuid, @@version`); err != nil {
		return fmt.Errorf("failed to get global variables: %w", err)
	}

	st.CurrentBinlog = bls.File
	return nil
}
