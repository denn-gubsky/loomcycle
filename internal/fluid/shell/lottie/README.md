# The Lottie library (RFC IR §4.9)

`lottie_light-5.13.0.*.js` is `build/player/lottie_light.min.js` of the npm
package lottie-web 5.13.0 (MIT, `LICENSE.md`), unchanged. The light build
draws SVG and has no expression engine, so it holds no `eval`.

    https://registry.npmjs.org/lottie-web/-/lottie-web-5.13.0.tgz
    sha512-+gfBXl6sxXMPe8tKQm7qzLnUy5DUPJPKIyRHwtpCpyUEYjHYRJC/5gjUvdkuO2c3JllrPtHXH5UJJK8LRYl5yQ==

The core serves it on a surface's own path, `./_fluid/lottie/<file>`, under
`script-src 'self'`, and the page loads it only for a tree with a `lottie`
node. The name carries the first 12 hex digits of the file's SHA-256, so a
browser may keep it for a year; `shell.go` and `shell.js` both name it, and
`lottie_test.go` checks that they agree with the file.
