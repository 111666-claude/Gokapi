package api

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/forceu/gokapi/internal/configuration/database"
	"github.com/forceu/gokapi/internal/helper"
	"github.com/forceu/gokapi/internal/models"
	"github.com/forceu/gokapi/internal/test"
)

// freezeClock replaces the package clock with a controllable frozen clock.
// It is automatically restored when the test finishes.
func freezeClock(t *testing.T, unixTime int64) *int64 {
	t.Helper()
	original := currentTime
	frozen := unixTime
	currentTime = func() time.Time {
		return time.Unix(frozen, 0)
	}
	t.Cleanup(func() {
		currentTime = original
	})
	return &frozen
}

// createRotationModKey creates an API key that is allowed to call the auth management endpoints
func createRotationModKey(t *testing.T) models.ApiKey {
	t.Helper()
	modKey := generateNewKey(false, idSuperAdmin, "rotation-mod", "")
	modKey.GrantPermission(models.ApiPermApiMod)
	database.SaveApiKey(modKey)
	return modKey
}

// createRegularKey creates a non-system, non-upload-request key that can be rotated
func createRegularKey(t *testing.T, permissions models.ApiPermission, expiry int64) models.ApiKey {
	t.Helper()
	key := models.ApiKey{
		Id:           "rot_" + helper.GenerateRandomString(LengthApiKey),
		PublicId:     helper.GenerateRandomString(LengthPublicId),
		FriendlyName: "rotation target",
		Permissions:  permissions,
		Expiry:       expiry,
		UserId:       idSuperAdmin,
	}
	database.SaveApiKey(key)
	return key
}

// authResult stores whether a key value authenticated, simulating the result one process observes
type authResult struct {
	keyId string
	valid bool
}

// authenticateAsTwoProcesses simulates two independent processes using two different key values
// concurrently, the way deployed scripts holding the old and the new key would hit the API at
// the same time. Both goroutines are released together to maximize overlap.
func authenticateAsTwoProcesses(t *testing.T, oldKeyId, newKeyId string, requiredPermission models.ApiPermission) (oldValid, newValid bool) {
	t.Helper()
	start := make(chan struct{})
	results := make(chan authResult, 2)
	var wg sync.WaitGroup
	authenticate := func(keyId string) {
		defer wg.Done()
		<-start
		_, _, ok := isValidApiKey(keyId, false, requiredPermission)
		results <- authResult{keyId: keyId, valid: ok}
	}
	wg.Add(2)
	go authenticate(oldKeyId)
	go authenticate(newKeyId)
	close(start)
	wg.Wait()
	close(results)
	for result := range results {
		switch result.keyId {
		case oldKeyId:
			oldValid = result.valid
		case newKeyId:
			newValid = result.valid
		}
	}
	return oldValid, newValid
}

func TestRotationFullFlowWithFrozenClock(t *testing.T) {
	// Anchor the frozen clock in the real past so that the rotation deadline also looks
	// expired to the database layer's own clock during garbage collection.
	baseTime := time.Now().Unix() - 10000
	frozen := freezeClock(t, baseTime)
	modKey := createRotationModKey(t)

	// No expiry: only the rotation state may invalidate the predecessor, never the key expiry,
	// so the garbage collection test below exercises the rotation finalizer in isolation.
	originalPermissions := models.ApiPermView | models.ApiPermUpload
	oldKey := createRegularKey(t, originalPermissions, 0)

	// Start a rotation with a 300 second overlap
	w, r := getRecorder("/auth/rotate", modKey.Id, []test.Header{
		{Name: "targetKey", Value: oldKey.PublicId},
		{Name: "overlapSeconds", Value: "300"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)
	var output models.ApiKeyRotationOutput
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &output))
	test.IsEqualString(t, output.Result, "OK")
	test.IsNotEmpty(t, output.Id)
	test.IsEqualBool(t, output.Id != oldKey.Id, true)
	test.IsEqualInt64(t, output.RotationEndsAt, baseTime+300)
	test.IsEqualInt64(t, output.PredecessorInvalidTime, baseTime+300)
	test.IsEqualString(t, output.RotationParent, oldKey.Id)

	storedParent, ok := database.GetApiKey(oldKey.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, storedParent.IsRotationParent(), true)
	test.IsEqualInt64(t, storedParent.RotationEndsAt, baseTime+300)

	successor, ok := database.GetApiKey(output.Id)
	test.IsEqualBool(t, ok, true)
	// The successor shares the original permissions and expiry ceiling, nothing is escalated
	test.IsEqual(t, successor.Permissions, originalPermissions)
	test.IsEqualInt64(t, successor.Expiry, 0)
	test.IsEqualInt(t, successor.UserId, idSuperAdmin)
	test.IsEqualString(t, successor.RotationParentId, oldKey.Id)
	test.IsEqualInt64(t, successor.RotationEndsAt, baseTime+300)
	test.IsEqualBool(t, successor.IsRotationSuccessor(), true)
	test.IsEqualBool(t, successor.IsSystemKey, false)

	// Two processes, one holding the old value and one holding the new value, both work
	oldValid, newValid := authenticateAsTwoProcesses(t, oldKey.Id, successor.Id, models.ApiPermNone)
	test.IsEqualBool(t, oldValid, true)
	test.IsEqualBool(t, newValid, true)

	// Still both valid one second before the overlap ends
	*frozen = baseTime + 299
	oldValid, newValid = authenticateAsTwoProcesses(t, oldKey.Id, successor.Id, models.ApiPermNone)
	test.IsEqualBool(t, oldValid, true)
	test.IsEqualBool(t, newValid, true)

	// At the end of the overlap the old value is rejected immediately, even though the
	// garbage collection has not run and the row is still in the database
	*frozen = baseTime + 300
	oldValid, newValid = authenticateAsTwoProcesses(t, oldKey.Id, successor.Id, models.ApiPermNone)
	test.IsEqualBool(t, oldValid, false)
	test.IsEqualBool(t, newValid, true)
	_, oldStillInDb := database.GetApiKey(oldKey.Id)
	test.IsEqualBool(t, oldStillInDb, true)

	// The successor cannot gain a permission the predecessor did not have
	_, _, canUploadAsSuccessor := isValidApiKey(successor.Id, false, models.ApiPermDelete)
	test.IsEqualBool(t, canUploadAsSuccessor, false)

	// Garbage collection removes the expired predecessor and detaches the successor
	database.RunGarbageCollection()
	_, oldStillInDb = database.GetApiKey(oldKey.Id)
	test.IsEqualBool(t, oldStillInDb, false)
	standaloneSuccessor, ok := database.GetApiKey(successor.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, standaloneSuccessor.IsInRotation(), false)
	test.IsEqual(t, standaloneSuccessor.Permissions, originalPermissions)
	test.IsEqualInt64(t, standaloneSuccessor.Expiry, 0)

	// The successor is now a regular key and can be rotated itself
	w, r = getRecorder("/auth/rotate", modKey.Id, []test.Header{
		{Name: "targetKey", Value: standaloneSuccessor.PublicId},
		{Name: "overlapSeconds", Value: "60"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)
}

func TestRotationConfirmRevokesOldKeyImmediately(t *testing.T) {
	baseTime := time.Now().Unix() - 5000
	freezeClock(t, baseTime)
	modKey := createRotationModKey(t)
	oldKey := createRegularKey(t, models.ApiPermView, 0)

	w, r := getRecorder("/auth/rotate", modKey.Id, []test.Header{
		{Name: "targetKey", Value: oldKey.Id},
		{Name: "overlapSeconds", Value: "600"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)
	var output models.ApiKeyRotationOutput
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &output))

	oldValid, newValid := authenticateAsTwoProcesses(t, oldKey.Id, output.Id, models.ApiPermNone)
	test.IsEqualBool(t, oldValid, true)
	test.IsEqualBool(t, newValid, true)

	// Confirming with the predecessor's private ID invalidates it immediately
	w, r = getRecorder("/auth/rotate/confirm", modKey.Id, []test.Header{
		{Name: "targetKey", Value: oldKey.Id},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)

	_, oldStillInDb := database.GetApiKey(oldKey.Id)
	test.IsEqualBool(t, oldStillInDb, false)
	successor, ok := database.GetApiKey(output.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, successor.IsInRotation(), false)

	oldValid, newValid = authenticateAsTwoProcesses(t, oldKey.Id, successor.Id, models.ApiPermNone)
	test.IsEqualBool(t, oldValid, false)
	test.IsEqualBool(t, newValid, true)

	// A second confirmation reports that no rotation is active
	w, r = getRecorder("/auth/rotate/confirm", modKey.Id, []test.Header{
		{Name: "targetKey", Value: successor.PublicId},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 400)

	// Confirming via the successor's public ID works for another rotation
	otherKey := createRegularKey(t, models.ApiPermView, 0)
	w, r = getRecorder("/auth/rotate", modKey.Id, []test.Header{
		{Name: "targetKey", Value: otherKey.PublicId},
		{Name: "overlapSeconds", Value: "600"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)
	var secondOutput models.ApiKeyRotationOutput
	test.IsNil(t, json.Unmarshal(w.Body.Bytes(), &secondOutput))
	secondSuccessor, ok := database.GetApiKey(secondOutput.Id)
	test.IsEqualBool(t, ok, true)

	w, r = getRecorder("/auth/rotate/confirm", modKey.Id, []test.Header{
		{Name: "targetKey", Value: secondSuccessor.PublicId},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)
	_, otherStillInDb := database.GetApiKey(otherKey.Id)
	test.IsEqualBool(t, otherStillInDb, false)
}

func TestRotationConcurrentCreatesSingleSuccessor(t *testing.T) {
	baseTime := time.Now().Unix() - 2000
	freezeClock(t, baseTime)
	oldKey := createRegularKey(t, models.ApiPermView, 0)

	const attempts = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	successes := make(chan models.ApiKey, attempts)
	failures := make(chan error, attempts)
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			successor, err := startRotation(oldKey, 120)
			if err != nil {
				failures <- err
				return
			}
			successes <- successor
		}()
	}
	close(start)
	wg.Wait()
	close(successes)
	close(failures)

	var created []models.ApiKey
	for successor := range successes {
		created = append(created, successor)
	}
	test.IsEqualInt(t, len(created), 1)
	test.IsEqualInt(t, len(failures), attempts-1)
	for err := range failures {
		test.IsEqualBool(t, err == errRotationAlreadyActive, true)
	}

	// Exactly one successor exists in the database, referencing the same predecessor
	successorCount := 0
	for _, key := range database.GetAllApiKeys() {
		if key.RotationParentId == oldKey.Id {
			successorCount++
			test.IsEqualString(t, key.Id, created[0].Id)
		}
	}
	test.IsEqualInt(t, successorCount, 1)

	// Both values remain usable while the single overlap period is active
	oldValid, newValid := authenticateAsTwoProcesses(t, oldKey.Id, created[0].Id, models.ApiPermNone)
	test.IsEqualBool(t, oldValid, true)
	test.IsEqualBool(t, newValid, true)

	// Starting another rotation through the HTTP API is rejected with 409 while one is active
	modKey := createRotationModKey(t)
	w, r := getRecorder("/auth/rotate", modKey.Id, []test.Header{
		{Name: "targetKey", Value: oldKey.PublicId},
		{Name: "overlapSeconds", Value: "120"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 409)

	// The successor itself cannot be rotated while the rotation is active
	w, r = getRecorder("/auth/rotate", modKey.Id, []test.Header{
		{Name: "targetKey", Value: created[0].PublicId},
		{Name: "overlapSeconds", Value: "120"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 409)
}

func TestRotationCannotEscalateOrRevive(t *testing.T) {
	baseTime := time.Now().Unix() - 1000
	freezeClock(t, baseTime)
	modKey := createRotationModKey(t)

	// A limited key produces a limited successor
	limitedKey := createRegularKey(t, models.ApiPermView, 0)
	successor, err := startRotation(limitedKey, 300)
	test.IsNil(t, err)
	test.IsEqual(t, successor.Permissions, models.ApiPermView)
	_, _, ok := isValidApiKey(successor.Id, false, models.ApiPermUpload)
	test.IsEqualBool(t, ok, false)
	_, _, ok = isValidApiKey(successor.Id, false, models.ApiPermApiMod)
	test.IsEqualBool(t, ok, false)
	test.IsNil(t, confirmRotation(successor))

	// Deleting a successor mid-rotation clears the predecessor's rotation state,
	// so the old key keeps working and can be rotated again instead of being stuck
	secondKey := createRegularKey(t, models.ApiPermView, 0)
	secondSuccessor, err := startRotation(secondKey, 300)
	test.IsNil(t, err)
	storedSecond, ok := database.GetApiKey(secondKey.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, storedSecond.IsRotationParent(), true)

	w, r := getRecorder("/auth/delete", modKey.Id, []test.Header{
		{Name: "targetKey", Value: secondSuccessor.PublicId},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)
	_, successorStillExists := database.GetApiKey(secondSuccessor.Id)
	test.IsEqualBool(t, successorStillExists, false)
	storedSecond, ok = database.GetApiKey(secondKey.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, storedSecond.IsInRotation(), false)
	_, _, oldStillValid := isValidApiKey(secondKey.Id, false, models.ApiPermNone)
	test.IsEqualBool(t, oldStillValid, true)

	thirdSuccessor, err := startRotation(secondKey, 300)
	test.IsNil(t, err)
	test.IsEqualBool(t, thirdSuccessor.Id != secondSuccessor.Id, true)

	// Deleting the predecessor finalises the rotation: its successor becomes standalone,
	// the deleted value cannot be "revived" by confirming afterwards
	w, r = getRecorder("/auth/delete", modKey.Id, []test.Header{
		{Name: "targetKey", Value: secondKey.Id},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)
	_, deletedParent := database.GetApiKey(secondKey.Id)
	test.IsEqualBool(t, deletedParent, false)
	standalone, ok := database.GetApiKey(thirdSuccessor.Id)
	test.IsEqualBool(t, ok, true)
	test.IsEqualBool(t, standalone.IsInRotation(), false)
	err = confirmRotation(thirdSuccessor)
	test.IsEqualBool(t, err == nil, true)
}

func TestRotationValidationAndRestrictions(t *testing.T) {
	baseTime := time.Now().Unix() - 500
	freezeClock(t, baseTime)
	modKey := createRotationModKey(t)
	oldKey := createRegularKey(t, models.ApiPermView, 0)

	for _, invalidOverlap := range []string{"0", "-5", "86401", "notanumber"} {
		w, r := getRecorder("/auth/rotate", modKey.Id, []test.Header{
			{Name: "targetKey", Value: oldKey.PublicId},
			{Name: "overlapSeconds", Value: invalidOverlap},
		})
		Process(w, r)
		test.IsEqualInt(t, w.Code, 400)
	}

	// The maximum allowed overlap is accepted
	w, r := getRecorder("/auth/rotate", modKey.Id, []test.Header{
		{Name: "targetKey", Value: oldKey.PublicId},
		{Name: "overlapSeconds", Value: "86400"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 200)
	storedOldKey, ok := database.GetApiKey(oldKey.Id)
	test.IsEqualBool(t, ok, true)
	test.IsNil(t, confirmRotation(storedOldKey))

	// Unknown key
	w, r = getRecorder("/auth/rotate", modKey.Id, []test.Header{
		{Name: "targetKey", Value: "does-not-exist"},
		{Name: "overlapSeconds", Value: "60"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 404)

	// System keys and file request keys cannot be rotated
	systemKey := models.ApiKey{
		Id: helper.GenerateRandomString(LengthApiKey), PublicId: helper.GenerateRandomString(LengthPublicId),
		FriendlyName: "system", IsSystemKey: true, UserId: idSuperAdmin,
	}
	database.SaveApiKey(systemKey)
	w, r = getRecorder("/auth/rotate", modKey.Id, []test.Header{
		{Name: "targetKey", Value: systemKey.Id},
		{Name: "overlapSeconds", Value: "60"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 403)

	uploadKey := models.ApiKey{
		Id: helper.GenerateRandomString(LengthApiKey), PublicId: helper.GenerateRandomString(LengthPublicId),
		FriendlyName: "upload request", UserId: idSuperAdmin, UploadRequestId: "filerequest-1",
	}
	database.SaveApiKey(uploadKey)
	w, r = getRecorder("/auth/rotate", modKey.Id, []test.Header{
		{Name: "targetKey", Value: uploadKey.Id},
		{Name: "overlapSeconds", Value: "60"},
	})
	Process(w, r)
	test.IsEqualInt(t, w.Code, 403)

	// The overlap cannot extend the key's expiry ceiling, and already-expired keys cannot be rotated
	expiringKey := createRegularKey(t, models.ApiPermView, baseTime+100)
	successor, err := startRotation(expiringKey, 300)
	test.IsNil(t, err)
	test.IsEqualInt64(t, successor.RotationEndsAt, baseTime+100)
	test.IsEqualInt64(t, successor.Expiry, baseTime+100)
	storedExpiringKey, ok := database.GetApiKey(expiringKey.Id)
	test.IsEqualBool(t, ok, true)
	test.IsNil(t, confirmRotation(storedExpiringKey))

	expiredKey := createRegularKey(t, models.ApiPermView, baseTime-10)
	_, err = startRotation(expiredKey, 300)
	test.IsEqualBool(t, err == errKeyNotEligible, true)
}
