package app

import (
	"context"
	"errors"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

type fakeGroupCreator struct {
	reqs  []*gmproto.GetOrCreateConversationRequest
	resps []*gmproto.GetOrCreateConversationResponse
	errs  []error
}

func (f *fakeGroupCreator) GetOrCreateConversation(_ context.Context, req *gmproto.GetOrCreateConversationRequest) (*gmproto.GetOrCreateConversationResponse, error) {
	// Snapshot the request because callers mutate fields before retrying.
	snap := &gmproto.GetOrCreateConversationRequest{
		Numbers: req.Numbers,
	}
	if req.RCSGroupName != nil {
		name := *req.RCSGroupName
		snap.RCSGroupName = &name
	}
	if req.CreateRCSGroup != nil {
		create := *req.CreateRCSGroup
		snap.CreateRCSGroup = &create
	}
	idx := len(f.reqs)
	f.reqs = append(f.reqs, snap)
	var resp *gmproto.GetOrCreateConversationResponse
	if idx < len(f.resps) {
		resp = f.resps[idx]
	}
	var err error
	if idx < len(f.errs) {
		err = f.errs[idx]
	}
	return resp, err
}

func TestNewGroupContactNumbersUsesMysteriousInt2(t *testing.T) {
	nums := NewGroupContactNumbers([]string{"+15550101001", "+15550101002"})
	if len(nums) != 2 {
		t.Fatalf("len(nums) = %d, want 2", len(nums))
	}
	for i, want := range []string{"+15550101001", "+15550101002"} {
		if nums[i].MysteriousInt != GroupContactNumberMysteriousInt {
			t.Errorf("nums[%d].MysteriousInt = %d, want %d", i, nums[i].MysteriousInt, GroupContactNumberMysteriousInt)
		}
		if nums[i].Number != want || nums[i].Number2 != want {
			t.Errorf("nums[%d] = (%q, %q), want (%q, %q)", i, nums[i].Number, nums[i].Number2, want, want)
		}
	}
}

func TestGetOrCreateGoogleGroupConversationHandlesCreateRCS(t *testing.T) {
	created := &gmproto.Conversation{
		ConversationID: "rcs-group-42",
		IsGroupChat:    true,
		Type:           gmproto.ConversationType_RCS,
	}
	fake := &fakeGroupCreator{
		resps: []*gmproto.GetOrCreateConversationResponse{
			{Status: gmproto.GetOrCreateConversationResponse_CREATE_RCS},
			{Status: gmproto.GetOrCreateConversationResponse_SUCCESS, Conversation: created},
		},
	}

	resp, err := GetOrCreateGoogleGroupConversation(context.Background(), fake, []string{"+15550101001", "+15550101002"}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fake.reqs) != 2 {
		t.Fatalf("calls = %d, want 2", len(fake.reqs))
	}
	if fake.reqs[0].CreateRCSGroup != nil {
		t.Fatalf("first call CreateRCSGroup = %v, want nil", *fake.reqs[0].CreateRCSGroup)
	}
	if fake.reqs[0].Numbers[0].MysteriousInt != GroupContactNumberMysteriousInt {
		t.Fatalf("first call MysteriousInt = %d, want %d", fake.reqs[0].Numbers[0].MysteriousInt, GroupContactNumberMysteriousInt)
	}
	if fake.reqs[1].CreateRCSGroup == nil || !*fake.reqs[1].CreateRCSGroup {
		t.Fatalf("second call CreateRCSGroup = %v, want true", fake.reqs[1].CreateRCSGroup)
	}
	if fake.reqs[1].RCSGroupName == nil || *fake.reqs[1].RCSGroupName != "" {
		t.Fatalf("second call RCSGroupName = %v, want empty string", fake.reqs[1].RCSGroupName)
	}
	if resp.GetConversation().GetConversationID() != "rcs-group-42" {
		t.Fatalf("conversation ID = %q, want %q", resp.GetConversation().GetConversationID(), "rcs-group-42")
	}
}

func TestGetOrCreateGoogleGroupConversationPreservesGroupNameOnCreateRCS(t *testing.T) {
	fake := &fakeGroupCreator{
		resps: []*gmproto.GetOrCreateConversationResponse{
			{Status: gmproto.GetOrCreateConversationResponse_CREATE_RCS},
			{Status: gmproto.GetOrCreateConversationResponse_SUCCESS, Conversation: &gmproto.Conversation{ConversationID: "rcs-named", IsGroupChat: true}},
		},
	}

	_, err := GetOrCreateGoogleGroupConversation(context.Background(), fake, []string{"+15550101001", "+15550101002"}, "Weekend Crew")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fake.reqs) != 2 {
		t.Fatalf("calls = %d, want 2", len(fake.reqs))
	}
	if fake.reqs[1].RCSGroupName == nil || *fake.reqs[1].RCSGroupName != "Weekend Crew" {
		t.Fatalf("second call RCSGroupName = %v, want %q", fake.reqs[1].RCSGroupName, "Weekend Crew")
	}
}

func TestGetOrCreateGoogleGroupConversationDirectSuccessSkipsRetry(t *testing.T) {
	existing := &gmproto.Conversation{ConversationID: "mms-group-1", IsGroupChat: true}
	fake := &fakeGroupCreator{
		resps: []*gmproto.GetOrCreateConversationResponse{
			{Status: gmproto.GetOrCreateConversationResponse_SUCCESS, Conversation: existing},
		},
	}

	resp, err := GetOrCreateGoogleGroupConversation(context.Background(), fake, []string{"+15550101001", "+15550101002"}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fake.reqs) != 1 {
		t.Fatalf("calls = %d, want 1", len(fake.reqs))
	}
	if resp.GetConversation().GetConversationID() != "mms-group-1" {
		t.Fatalf("conversation ID = %q, want %q", resp.GetConversation().GetConversationID(), "mms-group-1")
	}
}

func TestGetOrCreateGoogleGroupConversationPropagatesError(t *testing.T) {
	wantErr := errors.New("rpc timeout")
	fake := &fakeGroupCreator{
		errs: []error{wantErr},
	}

	_, err := GetOrCreateGoogleGroupConversation(context.Background(), fake, []string{"+15550101001", "+15550101002"}, "")
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if len(fake.reqs) != 1 {
		t.Fatalf("calls = %d, want 1", len(fake.reqs))
	}
}

func TestIsTransientGoogleSendFailure(t *testing.T) {
	if !IsTransientGoogleSendFailure(gmproto.SendMessageResponse_FAILURE_2) {
		t.Error("expected FAILURE_2 to be transient")
	}
	if !IsTransientGoogleSendFailure(gmproto.SendMessageResponse_FAILURE_3) {
		t.Error("expected FAILURE_3 to be transient")
	}
	if IsTransientGoogleSendFailure(gmproto.SendMessageResponse_SUCCESS) {
		t.Error("expected SUCCESS not to be transient")
	}
	if IsTransientGoogleSendFailure(gmproto.SendMessageResponse_FAILURE_4) {
		t.Error("expected FAILURE_4 not to be transient")
	}
}
