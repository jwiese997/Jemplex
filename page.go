package main

import _ "embed"

// activityHTML is the Activity page. HolyArrs serves it in a sandboxed frame
// with no network access, so its data comes from live.js, which the plugin
// builds on each request.
//
//go:embed page/activity.html
var activityHTML []byte
