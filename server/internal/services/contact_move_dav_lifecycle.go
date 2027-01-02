package services

import "sort"

func lockMovedContactDAVOperations(registry *contactDAVOperationLockRegistry, contactIDs []string) func() {
	lockedContactIDs := append([]string(nil), contactIDs...)
	sort.Strings(lockedContactIDs)

	releases := make([]func(), 0, len(lockedContactIDs))
	for _, contactID := range lockedContactIDs {
		releases = append(releases, registry.lock(contactID))
	}
	return func() {
		for index := len(releases) - 1; index >= 0; index-- {
			releases[index]()
		}
	}
}

func (s *ContactMoveService) runMovedContactDAVLifecycle(requests []davPublicationRequest, sourceTargets []contactRemoteDeletionTarget, targetVaultID string) {
	if s.davPushService == nil {
		return
	}
	s.davPushService.pushCapturedContactDelete(sourceTargets)
	for _, request := range requests {
		s.davPushService.pushContactRevisions(request.contactID, targetVaultID, request.mappings)
	}
}
