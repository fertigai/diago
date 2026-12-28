// SPDX-License-Identifier: MPL-2.0
// SPDX-FileCopyrightText: Copyright (c) 2024, Emir Aganovic

package diago

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// contactPeer answers every INVITE with 200 and its own offer. The next value
// in contacts is the user of the answer's Contact, empty sends no Contact.
type contactPeer struct {
	addr     sip.Uri
	client   *sipgo.Client
	contacts chan string
	requests chan *sip.Request
}

func newContactPeer(t *testing.T, contacts ...string) *contactPeer {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	port := conn.LocalAddr().(*net.UDPAddr).Port
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("peer"))
	require.NoError(t, err)
	srv, err := sipgo.NewServer(ua)
	require.NoError(t, err)
	client, err := sipgo.NewClient(ua, sipgo.WithClientHostname("127.0.0.1"), sipgo.WithClientPort(port))
	require.NoError(t, err)

	p := &contactPeer{
		addr:     sip.Uri{User: "peer", Host: "127.0.0.1", Port: port},
		client:   client,
		contacts: make(chan string, len(contacts)),
		requests: make(chan *sip.Request, 32),
	}
	for _, c := range contacts {
		p.contacts <- c
	}
	respond := func(req *sip.Request, tx sip.ServerTransaction, code int) {
		p.requests <- req
		tx.Respond(sip.NewResponseFromRequest(req, code, "", nil))
	}
	srv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		p.requests <- req
		res := sip.NewResponseFromRequest(req, sip.StatusOK, "OK", req.Body())
		res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		if user := <-p.contacts; user != "" {
			res.AppendHeader(p.contact(user))
		}
		tx.Respond(res)
	})
	srv.OnAck(func(req *sip.Request, tx sip.ServerTransaction) { p.requests <- req })
	srv.OnBye(func(req *sip.Request, tx sip.ServerTransaction) { respond(req, tx, sip.StatusOK) })
	srv.OnRefer(func(req *sip.Request, tx sip.ServerTransaction) { respond(req, tx, sip.StatusAccepted) })
	go srv.ServeUDP(conn)
	t.Cleanup(func() {
		ua.Close()
		conn.Close()
	})
	return p
}

func (p *contactPeer) contact(user string) *sip.ContactHeader {
	return &sip.ContactHeader{Address: sip.Uri{User: user, Host: p.addr.Host, Port: p.addr.Port}}
}

func (p *contactPeer) next(t *testing.T, method sip.RequestMethod) *sip.Request {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case req := <-p.requests:
			if req.Method == method {
				return req
			}
		case <-timeout:
			t.Fatalf("no %s received", method)
		}
	}
}

func dialContactPeer(t *testing.T, p *contactPeer) *DialogClientSession {
	ua, _ := sipgo.NewUA()
	t.Cleanup(func() { ua.Close() })
	dg := newDialer(ua)
	dialog, _, err := dg.Invite(t.Context(), p.addr, InviteOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { dialog.Close() })
	p.next(t, sip.ACK)
	return dialog
}

func TestIntegrationDialogClientAnswerWithoutContact(t *testing.T) {
	p := newContactPeer(t, "")
	dialog := dialContactPeer(t, p)
	ctx := t.Context()

	for name, action := range map[string]func() error{
		"Hold":      func() error { return dialog.Hold(ctx) },
		"Unhold":    func() error { return dialog.Unhold(ctx) },
		"ReInvite":  func() error { return dialog.ReInvite(ctx) },
		"KeepAlive": func() error { return dialog.reInviteKeepAlive(ctx) },
		"Refer":     func() error { return dialog.Refer(ctx, sip.Uri{User: "bob", Host: "127.0.0.1"}) },
	} {
		t.Run(name, func(t *testing.T) {
			require.NotPanics(t, func() {
				assert.ErrorIs(t, action(), sipgo.ErrDialogInviteNoContact)
			})
		})
	}

	// The call is still up and can be ended
	require.NoError(t, dialog.Context().Err())
	require.NoError(t, dialog.Hangup(ctx))
	p.next(t, sip.BYE)
}

func TestIntegrationDialogClientReferAfterLateContact(t *testing.T) {
	p := newContactPeer(t, "")
	dialog := dialContactPeer(t, p)

	// The peer's own target refresh gives the dialog a remote target
	dialog.setRemoteContact(p.contact("refreshed"))
	require.NotPanics(t, func() {
		require.NoError(t, dialog.Refer(t.Context(), sip.Uri{User: "bob", Host: "127.0.0.1"}))
	})
	assert.Equal(t, "refreshed", p.next(t, sip.REFER).Recipient.User)
}

// https://datatracker.ietf.org/doc/html/rfc3261#section-12.2.1.2
// A 2xx to a target refresh request replaces the remote target only if it has a Contact.
func TestIntegrationDialogClientReInviteWithoutContact(t *testing.T) {
	for name, action := range map[string]func(*DialogClientSession, context.Context) error{
		"Unhold":    func(d *DialogClientSession, ctx context.Context) error { return d.Unhold(ctx) },
		"ReInvite":  (*DialogClientSession).ReInvite,
		"KeepAlive": (*DialogClientSession).reInviteKeepAlive,
	} {
		t.Run(name, func(t *testing.T) {
			p := newContactPeer(t, "first", "second", "")
			dialog := dialContactPeer(t, p)

			require.NoError(t, dialog.Hold(t.Context()))
			assert.Equal(t, "second", p.next(t, sip.ACK).Recipient.User)

			require.NotPanics(t, func() {
				require.NoError(t, action(dialog, t.Context()))
			})
			assert.Equal(t, "second", p.next(t, sip.ACK).Recipient.User)
			assert.Equal(t, "second", dialog.RemoteContact().Address.User)
			require.NoError(t, dialog.Hangup(t.Context()))
		})
	}
}

func TestIntegrationDialogServerReInviteWithoutContact(t *testing.T) {
	ua, _ := sipgo.NewUA()
	defer ua.Close()
	dg := newDialer(ua)
	dialogs := make(chan *DialogServerSession, 1)
	require.NoError(t, dg.ServeBackground(t.Context(), func(d *DialogServerSession) {
		if _, err := d.Answer(AnswerOptions{}); err != nil {
			t.Error(err)
		}
		dialogs <- d
		<-d.Context().Done()
	}))

	p := newContactPeer(t, "second", "")
	sess, err := media.NewMediaSession(net.IPv4(127, 0, 0, 1), 0)
	require.NoError(t, err)
	defer sess.Close()
	invite := sip.NewRequest(sip.INVITE, sip.Uri{User: "alice", Host: "127.0.0.1", Port: dg.transports[0].BindPort})
	invite.AppendHeader(p.contact("first"))
	invite.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	invite.SetBody(sess.LocalSDP(false))
	res, err := p.client.Do(t.Context(), invite)
	require.NoError(t, err)
	require.Equal(t, sip.StatusOK, res.StatusCode)
	ack := sip.NewRequest(sip.ACK, res.Contact().Address)
	sip.CopyHeaders("From", invite, ack)
	sip.CopyHeaders("To", res, ack)
	sip.CopyHeaders("Call-ID", invite, ack)
	ack.AppendHeader(&sip.CSeqHeader{SeqNo: invite.CSeq().SeqNo, MethodName: sip.ACK})
	require.NoError(t, p.client.WriteRequest(ack))
	dialog := <-dialogs

	require.NoError(t, dialog.Hold(t.Context()))
	assert.Equal(t, "second", p.next(t, sip.ACK).Recipient.User)
	require.NoError(t, dialog.Unhold(t.Context()))
	assert.Equal(t, "second", p.next(t, sip.ACK).Recipient.User)
	assert.Equal(t, "second", dialog.RemoteContact().Address.User)
	require.NoError(t, dialog.Hangup(t.Context()))
}
