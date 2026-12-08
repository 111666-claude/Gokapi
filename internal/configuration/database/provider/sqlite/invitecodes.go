package sqlite

import (
	"database/sql"
	"errors"

	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
)

const inviteCodeColumns = `"Id", "RequestId", "Code", "State", "ReservationId", "CreatedAt", "ReservedAt", "UsedAt", "RevokedAt"`

type schemaInviteCode struct {
	Id            string
	RequestId     string
	Code          string
	State         int
	ReservationId string
	CreatedAt     int64
	ReservedAt    int64
	UsedAt        int64
	RevokedAt     int64
}

func (row schemaInviteCode) ToModel() models.InviteCode {
	return models.InviteCode{
		Id:            row.Id,
		RequestId:     row.RequestId,
		Code:          row.Code,
		State:         models.InviteCodeState(row.State),
		ReservationId: row.ReservationId,
		CreatedAt:     row.CreatedAt,
		ReservedAt:    row.ReservedAt,
		UsedAt:        row.UsedAt,
		RevokedAt:     row.RevokedAt,
	}
}

func scanInviteCode(scanner interface {
	Scan(dest ...any) error
}) (models.InviteCode, error) {
	var row schemaInviteCode
	err := scanner.Scan(&row.Id, &row.RequestId, &row.Code, &row.State, &row.ReservationId,
		&row.CreatedAt, &row.ReservedAt, &row.UsedAt, &row.RevokedAt)
	if err != nil {
		return models.InviteCode{}, err
	}
	return row.ToModel(), nil
}

// SaveInviteCode stores (upserts) a one-time upload invitation code
func (p DatabaseProvider) SaveInviteCode(code models.InviteCode) {
	_, err := p.sqliteDb.Exec(`INSERT OR REPLACE INTO InviteCodes
		("Id", "RequestId", "Code", "State", "ReservationId", "CreatedAt", "ReservedAt", "UsedAt", "RevokedAt")
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		code.Id, code.RequestId, code.Code, int(code.State), code.ReservationId,
		code.CreatedAt, code.ReservedAt, code.UsedAt, code.RevokedAt)
	helper.Check(err)
}

// GetInviteCodesByRequest returns all invitation codes of a file request, ordered by creation date
func (p DatabaseProvider) GetInviteCodesByRequest(requestId string) []models.InviteCode {
	result := make([]models.InviteCode, 0)
	rows, err := p.sqliteDb.Query(`SELECT `+inviteCodeColumns+` FROM InviteCodes WHERE "RequestId" = ? ORDER BY "CreatedAt" ASC, "Id" ASC`, requestId)
	helper.Check(err)
	defer rows.Close()
	for rows.Next() {
		code, err := scanInviteCode(rows)
		helper.Check(err)
		result = append(result, code)
	}
	return result
}

// GetInviteCode returns the invitation code with the given internal ID of a request
func (p DatabaseProvider) GetInviteCode(requestId, codeId string) (models.InviteCode, bool) {
	if codeId == "" {
		return models.InviteCode{}, false
	}
	row := p.sqliteDb.QueryRow(`SELECT `+inviteCodeColumns+` FROM InviteCodes WHERE "RequestId" = ? AND "Id" = ?`, requestId, codeId)
	code, err := scanInviteCode(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return models.InviteCode{}, false
		}
		helper.Check(err)
		return models.InviteCode{}, false
	}
	return code, true
}

// GetInviteCodeBySecret returns the invitation code matching the presented secret of a request
func (p DatabaseProvider) GetInviteCodeBySecret(requestId, secret string) (models.InviteCode, bool) {
	if requestId == "" || secret == "" {
		return models.InviteCode{}, false
	}
	row := p.sqliteDb.QueryRow(`SELECT `+inviteCodeColumns+` FROM InviteCodes WHERE "RequestId" = ? AND "Code" = ?`, requestId, secret)
	code, err := scanInviteCode(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return models.InviteCode{}, false
		}
		helper.Check(err)
		return models.InviteCode{}, false
	}
	return code, true
}

// DeleteInviteCodesByRequest deletes all invitation codes of a file request
func (p DatabaseProvider) DeleteInviteCodesByRequest(requestId string) {
	if requestId == "" {
		return
	}
	_, err := p.sqliteDb.Exec(`DELETE FROM InviteCodes WHERE "RequestId" = ?`, requestId)
	helper.Check(err)
}
