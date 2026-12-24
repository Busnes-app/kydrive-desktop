package engine

// mayDelete is the one decision whether synced copies may be deleted from this computer.
// Every path that deletes a synced copy (evict) asks it with the facts it has; anything not
// listed here keeps the copy (in place, or in Unsynced/). An edit that never uploaded is never
// deleted whatever the answer: evict moves it to Unsynced/.
//
// Yes, and only for:
//   - an unchoose: the user's own choice, unless the workspace is encrypted now, since the server
//     then has no plain copy to download again;
//   - a delete in the app's file browser, unless the head went back as below;
//   - a wipe this computer recorded (the server revoked it with wipe, or the user unlinked it
//     removing files);
//   - a move, a removal in the feed, an item missing from a snapshot, or a synced copy replaced
//     by the server's version, unless the head went back (a server restored from an earlier
//     state) and has not confirmed the copy since;
//   - lost access: both lists of the pass leave the workspace out, the workspace itself refuses
//     (KyDrive's own 403), the server confirms this computer's recorded account, and
//     LostAfter plus the spread has been counted, with the head not gone back.
func mayDelete(f deleteFacts) bool {
	switch f.Cause {
	case causeUnchoose:
		return !f.Sealed
	case causeWipe:
		return f.Wipe
	case causeMoved, causeFeed, causeSnapshot, causeReplaced, causeDeleted:
		return !f.HeadBack
	case causeLost:
		return f.First == listAbsent && f.Second == listAbsent && f.Probe == probeRefused &&
			f.Identity == identitySame && f.Counted && !f.HeadBack
	}
	return false
}

// deleteFacts is everything mayDelete decides from.
type deleteFacts struct {
	Cause         deleteCause
	First, Second listing // the pass's list, and the second list asked at the bound
	Probe         probeAnswer
	Identity      identity
	Counted       bool // LostAfter plus the spread counted while lost
	HeadBack      bool // the head is below the cursor, or the file's record says it was (Item.HeadBack)
	Wipe          bool // a wipe is recorded (config wipe)
	Sealed        bool // the workspace, or the whole server, is marked as encrypted
}

// deleteCause is why synced copies would go.
type deleteCause int

const (
	causeUnchoose deleteCause = iota // the user unchose the workspace
	causeWipe                        // a wipe runs
	causeMoved                       // the server has the item elsewhere; it downloads again
	causeFeed                        // the feed removed the item
	causeSnapshot                    // a snapshot no longer has the item
	causeLost                        // access to the workspace is gone
	causeReplaced                    // the server has another version of the synced copy
	causeDeleted                     // the user deleted it here; the next push trashes it on the server
	causeCount
)

// listing is what one workspace list said about the workspace.
type listing int

const (
	listNotAsked listing = iota
	listListed
	listAbsent
	listFailed // no answer
	listingCount
)

// probeAnswer is what a signed-in request to the workspace itself got.
type probeAnswer int

const (
	probeNotAsked probeAnswer = iota
	probeOK                   // KyDrive answered: the feed, or a snapshot page
	probeRefused              // KyDrive's own 403 (api.Error.WorkspaceDenied)
	probeOther                // anything else: a timeout, a 5xx, a proxy's page, a plain 410
	probeCount
)

// identity is whether the server confirmed the account this computer recorded.
type identity int

const (
	identityUnknown   identity = iota // not asked, failed, or nothing recorded to compare
	identitySame                      // a successful answer matching what is recorded
	identityDifferent                 // a successful answer naming another account
	identityCount
)
