// Package simulcast identifies incoming streams by mid and RID and detects keyframes.
//
// Resolver maps incoming packets to their mid and RID. IsKeyframe tells whether a packet starts a keyframe.
// Layer selection and forwarding belong to the application.
package simulcast
