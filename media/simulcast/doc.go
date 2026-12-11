// Package simulcast identifies simulcast layers by RID and detects keyframes.
//
// Resolver maps incoming packets to a RID. IsKeyframe tells whether a packet starts a keyframe.
// Layer selection and forwarding belong to the application.
package simulcast
