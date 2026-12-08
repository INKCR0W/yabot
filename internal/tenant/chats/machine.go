package chats

import (
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
)

type ChatState string

const (
	NoRecord   ChatState = ""
	Onboarding ChatState = "onboarding"
	Active     ChatState = "active"
	Degraded   ChatState = "degraded"
	Removed    ChatState = "removed"
)

func (s ChatState) isPresent() bool {
	return s == Onboarding || s == Active || s == Degraded
}

type BotRights uint8

const (
	ManageChat BotRights = 1 << iota
	DeleteMessages
	RestrictMembers
	InviteUsers
	PinMessages
	PromoteMembers
	ChangeInfo
)

type RemovedReason string

const (
	RemovedLeft      RemovedReason = "left"
	RemovedKicked    RemovedReason = "kicked"
	RemovedMigrated  RemovedReason = "migrated"
	RemovedForbidden RemovedReason = "forbidden"
	RemovedChatGone  RemovedReason = "chat_gone"
	RemovedByPurge   RemovedReason = "purge"
	RemovedByIdle    RemovedReason = "idle"
)

// Record uses Unix seconds for stored times and zero for absent optional values.
type Record struct {
	ChatID         int64
	Type           models.ChatType
	Title          string
	State          ChatState
	BotRights      BotRights
	GuardAssigned  bool
	OwnerID        int64
	AddedAt        int64
	UpdatedAt      int64
	EverActive     bool
	RemovedAt      int64
	RemovedReason  RemovedReason
	MigratedTo     int64
	PurgeAfter     int64
	PurgeRequested bool
	Watermark      dispatch.Order
}

// State belongs to one chat. Keep Record.ChatID set even when Record.State is NoRecord.
type State struct {
	Record          Record
	MemoryWatermark dispatch.Order
	MemberEpoch     uint64
	// Version tracks changes to chat facts outside Probe triggers and completions.
	// Retain it with a recordless chat's memory watermark.
	Version       uint64
	OwnerRevision uint64
	Probe         ProbeState
	JoinByRequest bool
	GuardKnown    bool
}

func (s State) MembershipSnapshot() MembershipSnapshot {
	return MembershipSnapshot{Exists: s.Record.State != NoRecord, Epoch: s.MemberEpoch}
}

type MembershipSnapshot struct {
	Exists bool
	Epoch  uint64
}

type Policy struct {
	AcceptNewChats   bool
	Banned           bool
	RemovedRetention time.Duration
	IdleLeaveAfter   time.Duration
}

const (
	ProbeInterval = 10 * time.Minute
	// ViewedProbeInterval limits Probes requested by an owner opening the chat page.
	ViewedProbeInterval = 5 * time.Second
	MessageCooldown     = 24 * time.Hour
)

type Membership struct {
	Status   models.ChatMemberType
	IsMember bool
	Rights   BotRights
}

type ProbeTrigger string

const (
	ProbeTransition     ProbeTrigger = "transition"
	ProbeUnknown        ProbeTrigger = "report_unknown"
	ProbePermissionLost ProbeTrigger = "report_permission_lost"
	ProbeOwnerStale     ProbeTrigger = "report_owner_stale"
	ProbePeriodic       ProbeTrigger = "periodic"
	ProbePurge          ProbeTrigger = "purge"
	ProbeIdle           ProbeTrigger = "idle"
	ProbeViewed         ProbeTrigger = "viewed"
)

type FollowUp struct {
	Onboarding   bool
	LanguageCode string
	Idle         bool
}

type ProbeRequest struct {
	Trigger       ProbeTrigger
	Version       uint64
	OwnerRevision uint64
	MemberEpoch   uint64
	Erasure       erasure.Mark
	StartedAt     time.Time
}

// An empty InFlight.Trigger means no Probe is running.
type ProbeState struct {
	InFlight       ProbeRequest
	Actions        FollowUp
	Pending        bool
	PendingActions FollowUp
	LastStarted    time.Time
	// IdlePending asks the shard to submit ProbeIdle once LastStarted + ProbeInterval is due.
	// A fresh Probe may take this check earlier if it is exempt from the interval.
	IdlePending bool
}

type ProbeChat struct {
	Result        sender.Result
	Type          models.ChatType
	Title         string
	GuardAssigned bool
	// GuardVisible reports that getChat returned guard_bot at all, which Telegram does only for administrators.
	GuardVisible  bool
	JoinByRequest bool
}

type ProbeMember struct {
	Result     sender.Result
	Membership Membership
}

type ProbeAdmins struct {
	Result    sender.Result
	CreatorID int64
}

type LeaveSource string

const (
	LeaveRejected LeaveSource = "rejected"
	LeavePurge    LeaveSource = "purge"
	LeaveIdle     LeaveSource = "idle"
	LeaveBanned   LeaveSource = "banned"
)

type Event interface{ isEvent() }

type MemberUpdate struct {
	Order        dispatch.Order
	Type         models.ChatType
	Title        string
	Old, New     Membership
	LanguageCode string
}

type ProbeTriggered struct{ Trigger ProbeTrigger }

// ProbeFinished carries the request returned by BeginProbe. Leave unattempted stages zero.
type ProbeFinished struct {
	Request ProbeRequest
	Chat    ProbeChat
	Member  ProbeMember
	Admins  ProbeAdmins
	// SkipOwner blocks persisting the observed creator when the erasure gate rejects it.
	SkipOwner bool
}

type MigrationReported struct{ To int64 }

type OwnerSet struct{ UserID int64 }

type purgeRequested struct {
	userID int64
	epoch  uint64
}

type LeaveFinished struct {
	Source      LeaveSource
	Membership  MembershipSnapshot
	FactVersion uint64 // From the idle leave request.
	Result      sender.Result
}

type ClearFinished struct {
	RemovedAt   int64
	MemberEpoch uint64
}

func (MemberUpdate) isEvent()      {}
func (ProbeTriggered) isEvent()    {}
func (ProbeFinished) isEvent()     {}
func (MigrationReported) isEvent() {}
func (OwnerSet) isEvent()          {}
func (purgeRequested) isEvent()    {}
func (LeaveFinished) isEvent()     {}
func (ClearFinished) isEvent()     {}

type Effect interface{ isEffect() }

type Persist struct{ Record Record }
type DeleteRecord struct{ ChatID int64 }
type UpdateWatermark struct{ Order dispatch.Order }

// StartProbe reserves no in-flight slot until the runtime calls BeginProbe.
type StartProbe struct {
	Trigger ProbeTrigger
	Actions FollowUp
}

// When rendered, text uses the explicit group language, then Actor, then English.
type LanguageCandidates struct {
	Actor string
}

// Use OnboardingMessage.GuardAssigned only when GuardKnown is true.
type OnboardingMessage struct {
	Language         LanguageCandidates
	GuardAssigned    bool
	GuardKnown       bool
	JoinByRequest    bool
	NeedsInviteUsers bool
}

type DowngradeMessage struct{ Language LanguageCandidates }

type LeaveChat struct {
	Source      LeaveSource
	Membership  MembershipSnapshot
	FactVersion uint64 // Version verified by the idle Probe.
}

type ReplyStatus string

const (
	ReplyOK        ReplyStatus = "ok"
	ReplyForbidden ReplyStatus = "forbidden"
)

type Reply struct {
	Status ReplyStatus
}

type MetricKind string

const (
	ProbeOutcome     MetricKind = "probe_outcome"
	ProbeInFlight    MetricKind = "probe_in_flight"
	ProbeLimited     MetricKind = "probe_limited"
	ProbeStaleResult MetricKind = "probe_stale_result"
	InvalidMember    MetricKind = "invalid_member"
	LeaveOutcome     MetricKind = "leave_outcome"
)

type Metric struct {
	Kind    MetricKind
	Trigger ProbeTrigger
	Outcome telegram.Outcome
	Dropped sender.DropReason
	Error   bool
}

func (Persist) isEffect()           {}
func (DeleteRecord) isEffect()      {}
func (UpdateWatermark) isEffect()   {}
func (StartProbe) isEffect()        {}
func (OnboardingMessage) isEffect() {}
func (DowngradeMessage) isEffect()  {}
func (LeaveChat) isEffect()         {}
func (Reply) isEffect()             {}
func (Metric) isEffect()            {}

type Decision struct {
	Next           State
	Effects        []Effect
	NewMemberEpoch bool
	// Stale reports an ignored member update, leave completion, or clear completion.
	// An ignored Probe completion is reported by a ProbeStaleResult metric instead.
	// Any returned effects still apply.
	Stale bool
}

// Step proposes state and effects for one chat. If the first effect is Persist or DeleteRecord, publish Next
// and run remaining effects after commit, assigning a fresh shard sequence to Next.MemberEpoch if NewMemberEpoch is set.
// On write failure, discard the proposed record and post-commit effects.
// To permanently discard a ProbeFinished, apply AbandonProbe to the current state.
func Step(state State, event Event, now time.Time, policy Policy) Decision {
	s := step{next: state, now: now, policy: policy}
	var acceptedMembership bool
	switch ev := event.(type) {
	case MemberUpdate:
		acceptedMembership = s.memberUpdate(ev)
	case ProbeTriggered:
		s.triggerProbe(ev.Trigger, FollowUp{})
	case ProbeFinished:
		acceptedMembership = s.finishProbe(ev)
	case MigrationReported:
		if s.next.Record.State != NoRecord {
			s.reportMigration(ev)
		} else if s.next.Probe.InFlight.Trigger != "" {
			s.next.Version++
		}
	case OwnerSet:
		s.setOwner(ev)
	case purgeRequested:
		if s.next.Record.State == Removed {
			if s.next.Record.PurgeAfter > now.Unix() {
				s.next.Record.PurgeAfter = now.Unix()
			}
		} else if !s.next.Record.PurgeRequested {
			s.next.Record.PurgeRequested = true
			s.leaveForPurge()
		}
	case LeaveFinished:
		s.leaveFinished(ev)
	case ClearFinished:
		s.clearFinished(ev)
	default:
		panic("chats: unsupported event")
	}
	s.applyBan(acceptedMembership)
	if s.next.Record.State != NoRecord && s.next.Record != state.Record {
		s.effects = append([]Effect{Persist{Record: s.next.Record}}, s.effects...)
	}
	if advancesVersion(event, s.effects, state.Record, s.next.Record, s.newEpoch) {
		s.next.Version++
	}
	return Decision{Next: s.next, Effects: s.effects, NewMemberEpoch: s.newEpoch, Stale: s.stale}
}

func advancesVersion(event Event, effects []Effect, before, after Record, newEpoch bool) bool {
	switch event.(type) {
	case ProbeTriggered, ProbeFinished:
		return false
	}
	if newEpoch {
		return true
	}
	for _, effect := range effects {
		switch effect.(type) {
		case Persist:
			before.PurgeRequested, before.PurgeAfter = after.PurgeRequested, after.PurgeAfter
			return before != after
		case DeleteRecord, UpdateWatermark:
			return true
		}
	}
	return false
}

type step struct {
	next     State
	now      time.Time
	policy   Policy
	effects  []Effect
	newEpoch bool
	stale    bool
}
