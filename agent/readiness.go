package main

// Shared actionability evaluation used by get_workspace, get_diagnostics,
// and write guards so every interface agrees on can_act and its exact cause.
const displayStateOn = 2

type unattendedStatus struct {
	Enabled        bool   `json:"enabled"`
	Active         bool   `json:"active"`
	State          string `json:"state"`
	IdleTimeoutSec int    `json:"idle_timeout_sec"`
	RemainingSec   int64  `json:"remaining_sec"`
	WakeHeld       bool   `json:"wake_held"`
	Wakeups        uint64 `json:"wakeups"`
}

type readinessInput struct {
	UserID              int
	CredentialUnlocked  bool
	DeviceLocked        bool
	KeyguardLocked      bool
	WorkspaceAccess     bool
	Interactive         *bool
	DisplayValid        *bool
	VirtualDisplayState *int
	BridgeActionable    *bool
	BridgeReason        string
	ControlMode         string
	HelpRequested       bool
}

type readinessResult struct {
	CanAct  bool
	Reason  string
	Reasons []string
	Hints   []string
}

func evaluateReadiness(in readinessInput) readinessResult {
	var reasons []string
	var hints []string
	hintSeen := make(map[string]bool)
	add := func(reason, hint string) {
		if reason != "" {
			reasons = append(reasons, reason)
		}
		if hint != "" && !hintSeen[hint] {
			hintSeen[hint] = true
			hints = append(hints, hint)
		}
	}

	switch {
	case !in.CredentialUnlocked:
		add("bfu_locked", "unlock_locally")
	case in.UserID != 0:
		add("wrong_user", "switch_to_primary_user")
	case in.DeviceLocked:
		add("device_locked", "unlock_locally")
	case in.KeyguardLocked && !in.WorkspaceAccess:
		add("keyguard_locked", "unlock_locally")
	case !in.WorkspaceAccess:
		add("device_locked", "unlock_locally")
	}

	if in.Interactive != nil && !*in.Interactive {
		add("device_asleep", "wake_device_or_enable_unattended")
	}
	if in.DisplayValid != nil && !*in.DisplayValid {
		add("display_unavailable", "display_unavailable")
	} else if in.VirtualDisplayState != nil && *in.VirtualDisplayState != displayStateOn {
		add("display_inactive", "display_inactive")
	}

	if len(reasons) == 0 && in.BridgeActionable != nil && !*in.BridgeActionable {
		reason := in.BridgeReason
		if reason == "" {
			reason = "display_inactive"
		}
		add(reason, reason)
	}

	switch in.ControlMode {
	case "switching":
		add("handover_in_progress", "wait_for_handover")
	case "managed":
		if in.HelpRequested {
			add("awaiting_human", "awaiting_human")
		}
	default:
		add("manual_control", "observe_only_until_handback")
	}

	res := readinessResult{
		CanAct:  len(reasons) == 0,
		Reasons: reasons,
		Hints:   hints,
	}
	if len(reasons) > 0 {
		res.Reason = reasons[0]
	}
	return res
}
