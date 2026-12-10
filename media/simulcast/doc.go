// Package simulcast identifies simulcast layers by RID, detects keyframes and estimates per-layer
// bitrates.
//
// Resolver maps incoming packets to a RID. IsKeyframe tells whether a packet starts a keyframe.
// Rates estimates the bitrate of each layer. Layer selection and forwarding belong to the
// application.
package simulcast
