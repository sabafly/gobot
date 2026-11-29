package models

import (
	"testing"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
)

func TestBetModeIsValid(t *testing.T) {
	if !BetModePoll.IsValid() {
		t.Error("expected BetModePoll to be valid")
	}
	if !BetModeRace.IsValid() {
		t.Error("expected BetModeRace to be valid")
	}
	if BetMode("battle_royale").IsValid() {
		t.Error("expected legacy battle_royale mode to be invalid")
	}
	if BetMode("").IsValid() {
		t.Error("expected empty mode to be invalid")
	}
}

func TestBetStatusIsTerminal(t *testing.T) {
	nonTerminal := []BetStatus{BetStatusEntry, BetStatusVoting, BetStatusClosed}
	for _, s := range nonTerminal {
		if s.IsTerminal() {
			t.Errorf("expected %q to be non-terminal", s)
		}
	}
	terminal := []BetStatus{BetStatusFinished, BetStatusCancelled}
	for _, s := range terminal {
		if !s.IsTerminal() {
			t.Errorf("expected %q to be terminal", s)
		}
	}
}

func TestBetSessionHelpers(t *testing.T) {
	owner := snowflake.ID(12345)
	other := snowflake.ID(67890)
	session := &BetSession{
		OwnerID: owner,
		Status:  BetStatusVoting,
	}

	if err := session.BeforeCreate(nil); err != nil {
		t.Fatalf("BeforeCreate returned unexpected error: %v", err)
	}
	if session.ID == uuid.Nil {
		t.Error("expected BeforeCreate to populate UUID")
	}
	if !session.IsOwner(owner) {
		t.Error("expected IsOwner to return true for owner")
	}
	if session.IsOwner(other) {
		t.Error("expected IsOwner to return false for non-owner")
	}
	if session.IsTerminal() {
		t.Error("expected voting session to be non-terminal")
	}
	session.Status = BetStatusFinished
	if !session.IsTerminal() {
		t.Error("expected finished session to be terminal")
	}
}

func TestBetOptionAndWagerBeforeCreate(t *testing.T) {
	opt := &BetSessionOption{}
	if err := opt.BeforeCreate(nil); err != nil {
		t.Fatalf("BetSessionOption.BeforeCreate error: %v", err)
	}
	if opt.ID == uuid.Nil {
		t.Error("expected option UUID to be populated")
	}

	wager := &BetWager{}
	if err := wager.BeforeCreate(nil); err != nil {
		t.Fatalf("BetWager.BeforeCreate error: %v", err)
	}
	if wager.ID == uuid.Nil {
		t.Error("expected wager UUID to be populated")
	}
}
