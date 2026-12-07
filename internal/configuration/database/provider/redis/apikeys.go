package redis

import (
	"strings"

	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
	redigo "github.com/gomodule/redigo/redis"
)

const (
	prefixApiKeys = "apikey:"
)

// apiKeyRedis is the storage representation of an API key. Redis hashes cannot
// store slices, so the optional file scope is kept as a comma-separated string
// and converted to models.ApiKey.AllowedFileIds on read.
type apiKeyRedis struct {
	models.ApiKey
	AllowedFileIdsRaw string `redis:"AllowedFileIds"`
}

func scopeToCsv(ids []string) string {
	return strings.Join(ids, ",")
}

func scopeFromCsv(raw string) []string {
	if raw == "" {
		return nil
	}
	return strings.Split(raw, ",")
}

func dbToApiKey(id string, input []any) (models.ApiKey, error) {
	var stored apiKeyRedis
	err := redigo.ScanStruct(input, &stored)
	stored.Id = strings.Replace(id, prefixApiKeys, "", 1)
	if err != nil {
		return models.ApiKey{}, err
	}
	result := stored.ApiKey
	result.AllowedFileIds = scopeFromCsv(stored.AllowedFileIdsRaw)
	return result, nil
}

// GetAllApiKeys returns a map with all API keys
func (p DatabaseProvider) GetAllApiKeys() map[string]models.ApiKey {
	result := make(map[string]models.ApiKey)
	maps := p.getAllHashesWithPrefix(prefixApiKeys)
	for k, v := range maps {
		apiKey, err := dbToApiKey(k, v)
		helper.Check(err)
		result[apiKey.Id] = apiKey
	}
	return result
}

// GetApiKey returns a models.ApiKey if valid or false if the ID is not valid
func (p DatabaseProvider) GetApiKey(id string) (models.ApiKey, bool) {
	result, ok := p.getHashMap(prefixApiKeys + id)
	if !ok {
		return models.ApiKey{}, false
	}
	apikey, err := dbToApiKey(id, result)
	helper.Check(err)
	return apikey, true
}

// GetApiKeyByPublicKey returns an API key by using the public key
func (p DatabaseProvider) GetApiKeyByPublicKey(publicKey string) (string, bool) {
	keys := p.GetAllApiKeys()
	for _, key := range keys {
		if key.PublicId == publicKey {
			return key.Id, true
		}
	}
	return "", false
}

// SaveApiKey saves the API key to the database
func (p DatabaseProvider) SaveApiKey(apikey models.ApiKey) {
	stored := apiKeyRedis{ApiKey: apikey, AllowedFileIdsRaw: scopeToCsv(apikey.AllowedFileIds)}
	p.setHashMap(p.buildArgs(prefixApiKeys + apikey.Id).AddFlat(stored))
	if apikey.Expiry != 0 {
		p.setExpiryAt(prefixApiKeys+apikey.Id, apikey.Expiry)
	}
}

// UpdateTimeApiKey writes the content of LastUsage to the database
func (p DatabaseProvider) UpdateTimeApiKey(apikey models.ApiKey) {
	p.SaveApiKey(apikey)
}

// DeleteApiKey deletes an API key with the given ID
func (p DatabaseProvider) DeleteApiKey(id string) {
	p.deleteKey(prefixApiKeys + id)
}
