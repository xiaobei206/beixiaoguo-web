module github.com/xiaobei206/beixiaoguo-web

go 1.24

require (
	github.com/beilunyang/openhongguo v1.1.3
	github.com/gen2brain/h265 v0.3.2
)

// Pin the SDK to the user's actively maintained fork rather than upstream main.
replace github.com/beilunyang/openhongguo => github.com/xiaobei206/openhongguo v1.1.3
