package server

import "testing"

func TestProtectedStateCancelsSftpSessions(t *testing.T) {
	tests := []struct {
		name string
		set  func(*Server)
	}{
		{
			name: "installing",
			set: func(s *Server) {
				s.SetInstalling(true)
			},
		},
		{
			name: "transferring",
			set: func(s *Server) {
				s.SetTransferring(true)
			},
		},
		{
			name: "restoring",
			set: func(s *Server) {
				s.SetRestoring(true)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := New(nil)
			if err != nil {
				t.Fatal(err)
			}

			ctx := srv.Sftp().Context("user")
			tt.set(srv)

			select {
			case <-ctx.Done():
			default:
				t.Fatal("expected SFTP session context to be canceled")
			}
		})
	}
}

func TestProtectedStatesAreMutuallyExclusive(t *testing.T) {
	s, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}

	if !s.StartInstalling() {
		t.Fatal("expected StartInstalling to succeed")
	}
	if s.StartRestoring() || s.StartTransferring() || s.StartInstalling() {
		t.Fatal("expected other protected states to be rejected while installing")
	}
	s.SetInstalling(false)

	if !s.StartRestoring() {
		t.Fatal("expected StartRestoring to succeed")
	}
	if s.StartInstalling() || s.StartTransferring() || s.StartRestoring() {
		t.Fatal("expected other protected states to be rejected while restoring")
	}
	s.SetRestoring(false)

	if !s.StartTransferring() {
		t.Fatal("expected StartTransferring to succeed")
	}
	if s.StartInstalling() || s.StartRestoring() || s.StartTransferring() {
		t.Fatal("expected other protected states to be rejected while transferring")
	}
	s.SetTransferring(false)
}
