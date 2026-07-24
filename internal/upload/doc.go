// Package upload uploads HTML mail bodies to the optional Cloudflare Worker
// (bearer-authenticated, with timeout) so recipients can view them in a
// browser; failures degrade gracefully.
package upload
