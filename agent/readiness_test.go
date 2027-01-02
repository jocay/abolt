package main

import "testing"

func boolPtr(v bool) *bool { return &v }
func intPtr(v int) *int    { return &v }

func TestEvaluateReadinessMatrix(t *testing.T) {
	tests := []struct {
		name       string
		in         readinessInput
		wantAct    bool
		wantReason string
	}{
		{
			name: "healthy managed screen",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: true, WorkspaceAccess: true,
				Interactive: boolPtr(true), DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(2),
				ControlMode: "managed",
			},
			wantAct: true, wantReason: "",
		},
		{
			name: "startup black screen keeps virtual display active and actionable",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: true, WorkspaceAccess: true,
				Interactive: boolPtr(true), DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(2),
				BridgeActionable: boolPtr(true), ControlMode: "managed",
			},
			wantAct: true, wantReason: "",
		},
		{
			name: "normal sleep regression reports device_asleep despite unlocked and valid display",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: true, DeviceLocked: false, KeyguardLocked: false,
				WorkspaceAccess: true, Interactive: boolPtr(false),
				DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(1),
				ControlMode: "managed",
			},
			wantAct: false, wantReason: "device_asleep",
		},
		{
			name: "virtual display off while interactive reports display_inactive",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: true, WorkspaceAccess: true,
				Interactive: boolPtr(true), DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(1),
				ControlMode: "managed",
			},
			wantAct: false, wantReason: "display_inactive",
		},
		{
			name: "invalid virtual display reports display_unavailable",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: true, WorkspaceAccess: true,
				Interactive: boolPtr(true), DisplayValid: boolPtr(false), VirtualDisplayState: intPtr(2),
				ControlMode: "managed",
			},
			wantAct: false, wantReason: "display_unavailable",
		},
		{
			name: "bfu locked takes highest priority",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: false, DeviceLocked: true, WorkspaceAccess: false,
				Interactive: boolPtr(false), DisplayValid: boolPtr(false), VirtualDisplayState: intPtr(1),
				ControlMode: "manual",
			},
			wantAct: false, wantReason: "bfu_locked",
		},
		{
			name: "wrong user rejected",
			in: readinessInput{
				UserID: 10, CredentialUnlocked: true, WorkspaceAccess: false,
				Interactive: boolPtr(true), DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(2),
				ControlMode: "managed",
			},
			wantAct: false, wantReason: "wrong_user",
		},
		{
			name: "credential device lock rejected",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: true, DeviceLocked: true, KeyguardLocked: true,
				WorkspaceAccess: false, Interactive: boolPtr(true),
				DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(2),
				ControlMode: "managed",
			},
			wantAct: false, wantReason: "device_locked",
		},
		{
			name: "strict keyguard lock rejected",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: true, DeviceLocked: false, KeyguardLocked: true,
				WorkspaceAccess: false, Interactive: boolPtr(true),
				DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(2),
				ControlMode: "managed",
			},
			wantAct: false, wantReason: "keyguard_locked",
		},
		{
			name: "swipe policy allows unlocked keyguard when interactive",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: true, DeviceLocked: false, KeyguardLocked: true,
				WorkspaceAccess: true, Interactive: boolPtr(true),
				DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(2),
				ControlMode: "managed",
			},
			wantAct: true, wantReason: "",
		},
		{
			name: "manual ownership blocks AI writes",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: true, WorkspaceAccess: true,
				Interactive: boolPtr(true), DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(2),
				ControlMode: "manual",
			},
			wantAct: false, wantReason: "manual_control",
		},
		{
			name: "switching ownership blocks AI writes",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: true, WorkspaceAccess: true,
				Interactive: boolPtr(true), DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(2),
				ControlMode: "switching",
			},
			wantAct: false, wantReason: "handover_in_progress",
		},
		{
			name: "request_help pauses managed writes",
			in: readinessInput{
				UserID: 0, CredentialUnlocked: true, WorkspaceAccess: true,
				Interactive: boolPtr(true), DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(2),
				ControlMode: "managed", HelpRequested: true,
			},
			wantAct: false, wantReason: "awaiting_human",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := evaluateReadiness(tt.in)
			if got.CanAct != tt.wantAct || got.Reason != tt.wantReason {
				t.Fatalf("got (can_act=%t, reason=%q, reasons=%v), want (can_act=%t, reason=%q)",
					got.CanAct, got.Reason, got.Reasons, tt.wantAct, tt.wantReason)
			}
			if !got.CanAct && len(got.Hints) == 0 {
				t.Fatalf("expected non-empty hints when can_act=false")
			}
		})
	}
}

func TestNormalSleepCapturesBothSleepAndDisplayInactive(t *testing.T) {
	got := evaluateReadiness(readinessInput{
		UserID: 0, CredentialUnlocked: true, WorkspaceAccess: true,
		Interactive: boolPtr(false), DisplayValid: boolPtr(true), VirtualDisplayState: intPtr(1),
		ControlMode: "managed",
	})
	if got.CanAct || got.Reason != "device_asleep" {
		t.Fatalf("unexpected sleep result: %+v", got)
	}
	if len(got.Reasons) != 2 || got.Reasons[0] != "device_asleep" || got.Reasons[1] != "display_inactive" {
		t.Fatalf("expected both sleep and display_inactive reasons, got %v", got.Reasons)
	}
}
