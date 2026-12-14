package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"time"

	"counterfoil/internal/hris"
)

// Personas (spec §6) map each demo persona to a row of the HRIS file by
// associate ID only (rules/personas.json). The row itself is read from the
// HRIS source at run time (the workbook comes from CFOIL_HRIS_XLSX), so
// no row's data is in the repository.
type personasFile struct {
	Format string            `json:"format"`
	Note   string            `json:"note"`
	Rows   map[string]string `json:"rows"` // user id -> associate id
}

func loadPersonas(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("personas: %w", err)
	}
	var f personasFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("personas: %w", err)
	}
	if f.Format != "counterfoil.personas/v1" {
		return nil, fmt.Errorf("personas: format must be counterfoil.personas/v1")
	}
	if f.Rows == nil {
		f.Rows = map[string]string{}
	}
	return f.Rows, nil
}

// PersonaRows is user id -> associate id.
func (a *App) PersonaRows() map[string]string { return maps.Clone(a.personas) }

// PersonaRow reads the persona's row from the HRIS source. ok is false
// when the persona is unmapped, no source is configured, or the loaded
// file has no such row.
func (a *App) PersonaRow(userID string) (hris.Associate, bool, error) {
	id := a.personas[userID]
	if id == "" || a.hrisSrc == nil {
		return hris.Associate{}, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	as, err := a.hrisSrc.Get(ctx, id)
	switch {
	case errors.Is(err, os.ErrNotExist) || (err != nil && strings.Contains(err.Error(), "no employee with associate_id")):
		return hris.Associate{}, false, nil
	case err != nil:
		return hris.Associate{}, false, err
	}
	return as, true, nil
}
