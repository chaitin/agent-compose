package credentials_test

import "testing"

func TestIntegrationCredentialModelWorkflow(t *testing.T) {
	testCredentialModelWorkflow(t)
}

func TestE2ECredentialModelWorkflow(t *testing.T) {
	testCredentialModelWorkflow(t)
}

func testCredentialModelWorkflow(t *testing.T) {
	t.Helper()

	// Minting, the handle invariants, and the persisted row shape.
	TestNewHandleMintsShortLivedHashedHandle(t)
	TestNewHandleRefusesLongLivedAndUnattributableRequests(t)
	TestNewHandleIsNonRenewableThroughMinting(t)
	TestHandleValidateRejectsUnattributableAndIncompleteHandles(t)
	TestHandleOwnersAreNormalizedDeterministically(t)
	TestParseOwnersRejectsMalformedJSON(t)
	TestUnixMillisUsesZeroForUnsetTimes(t)

	// Authorization: attribution, lifetime, endpoint scope, owner scope.
	TestAuthorizeGrantsInScopeUse(t)
	TestAuthorizeExpiryIsExclusiveAtTheDeadline(t)
	TestAuthorizeRevocationTakesEffect(t)
	TestAuthorizeDeniesWithoutOwnerMetadata(t)
	TestAuthorizeForwardRightIsNotCredentialRight(t)
	TestAuthorizeDeniesOwnerNotGranted(t)
	TestAuthorizeBatchUsesOwnerIntersection(t)
	TestAuthorizeBatchDeniesDisjointAndEmptyOwnerSets(t)
	TestIntersectOwnersNormalizesAndRejectsMissingMetadata(t)

	// Injection planning over a fixed snapshot.
	TestSnapshotIsFixedAfterConstruction(t)
	TestPlanInjectionProducesHostScopedTLSRequiredSpec(t)
	TestPlanInjectionIsAllOrNothing(t)
	TestPlanInjectionDeniesHandleMissingFromSnapshot(t)
	TestPlanInjectionObservesRevocationFromTheSnapshot(t)
	TestPlanInjectionBatchesSharedHandleByOwnerIntersection(t)
	TestPlanInjectionRefusesTwoHandlesClaimingOneGuestVariable(t)
	TestPlanInjectionRefusesAHandleWithoutFingerprint(t)
}
