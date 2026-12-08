package redis

import (
	"cmp"
	"slices"

	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
	redigo "github.com/gomodule/redigo/redis"
)

const prefixInviteCodes = "fic:"

func sortInviteCodes(codes []models.InviteCode) {
	slices.SortFunc(codes, func(a, b models.InviteCode) int {
		return cmp.Or(
			cmp.Compare(a.CreatedAt, b.CreatedAt),
			cmp.Compare(a.Id, b.Id),
		)
	})
}

type redisInviteCode struct {
	Id            string `redis:"Id"`
	RequestId     string `redis:"RequestId"`
	Code          string `redis:"Code"`
	State         int    `redis:"State"`
	ReservationId string `redis:"ReservationId"`
	CreatedAt     int64  `redis:"CreatedAt"`
	ReservedAt    int64  `redis:"ReservedAt"`
	UsedAt        int64  `redis:"UsedAt"`
	RevokedAt     int64  `redis:"RevokedAt"`
}

func dbToInviteCode(input []any) (models.InviteCode, error) {
	var row redisInviteCode
	err := redigo.ScanStruct(input, &row)
	if err != nil {
		return models.InviteCode{}, err
	}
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
	}, nil
}

// SaveInviteCode stores (upserts) a one-time upload invitation code
func (p DatabaseProvider) SaveInviteCode(code models.InviteCode) {
	p.setHashMap(p.buildArgs(prefixInviteCodes + code.Id).AddFlat(code))
}

// GetInviteCodesByRequest returns all invitation codes of a file request
func (p DatabaseProvider) GetInviteCodesByRequest(requestId string) []models.InviteCode {
	result := make([]models.InviteCode, 0)
	for _, values := range p.getAllHashesWithPrefix(prefixInviteCodes) {
		code, err := dbToInviteCode(values)
		helper.Check(err)
		if code.RequestId == requestId {
			result = append(result, code)
		}
	}
	// Stable ordering by creation date, then ID
	sortInviteCodes(result)
	return result
}

// GetInviteCode returns the invitation code with the given internal ID of a request
func (p DatabaseProvider) GetInviteCode(requestId, codeId string) (models.InviteCode, bool) {
	if codeId == "" {
		return models.InviteCode{}, false
	}
	values, ok := p.getHashMap(prefixInviteCodes + codeId)
	if !ok {
		return models.InviteCode{}, false
	}
	code, err := dbToInviteCode(values)
	if err != nil {
		helper.Check(err)
		return models.InviteCode{}, false
	}
	if code.RequestId != requestId {
		return models.InviteCode{}, false
	}
	return code, true
}

// GetInviteCodeBySecret returns the invitation code matching the presented secret of a request
func (p DatabaseProvider) GetInviteCodeBySecret(requestId, secret string) (models.InviteCode, bool) {
	if requestId == "" || secret == "" {
		return models.InviteCode{}, false
	}
	for _, values := range p.getAllHashesWithPrefix(prefixInviteCodes) {
		code, err := dbToInviteCode(values)
		helper.Check(err)
		if code.RequestId == requestId && code.Code == secret {
			return code, true
		}
	}
	return models.InviteCode{}, false
}

// DeleteInviteCodesByRequest deletes all invitation codes of a file request
func (p DatabaseProvider) DeleteInviteCodesByRequest(requestId string) {
	for _, key := range p.getAllKeysWithPrefix(prefixInviteCodes) {
		values, ok := p.getHashMap(key)
		if !ok {
			continue
		}
		code, err := dbToInviteCode(values)
		if err != nil {
			helper.Check(err)
			continue
		}
		if code.RequestId == requestId {
			p.deleteKey(key)
		}
	}
}
