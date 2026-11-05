// Package canon defines the protocol-neutral intermediate representation.
//
// Every inbound protocol is converted into canon before being rendered into
// an upstream protocol, and every upstream response is converted back into
// canon before being rendered for the client. This keeps the number of
// conversion routines at 2N instead of N*N.
package canon
