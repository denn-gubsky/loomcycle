# Bundled fonts (RFC HM Amendment 4, §A4.4, D21)

Six SIL Open Font License 1.1 families, each as one variable woff2 subset to
Latin, Latin Extended and Cyrillic, with its licence beside it. The core
serves them on a surface's own path, `./_fluid/fonts/<file>`, under
`font-src 'self'`; `shell.css` declares them.

| File | Family | Source (google/fonts @ 1179807583d55291a13604e30b6affd988d08bb4) |
|---|---|---|
| `inter.*.woff2` | Inter | `ofl/inter/Inter[opsz,wght].ttf` |
| `sourceserif4.*.woff2` | Source Serif 4 | `ofl/sourceserif4/SourceSerif4[opsz,wght].ttf` |
| `jetbrainsmono.*.woff2` | JetBrains Mono | `ofl/jetbrainsmono/JetBrainsMono[wght].ttf` |
| `nunito.*.woff2` | Nunito | `ofl/nunito/Nunito[wght].ttf` |
| `fraunces.*.woff2` | Fraunces | `ofl/fraunces/Fraunces[SOFT,WONK,opsz,wght].ttf` |
| `atkinsonhyperlegiblenext.*.woff2` | Atkinson Hyperlegible Next | `ofl/atkinsonhyperlegiblenext/AtkinsonHyperlegibleNext[wght].ttf` |

Fraunces and Atkinson Hyperlegible Next have no Cyrillic; the stack after
them in the design's font role draws it. Only the upright styles ship.

Each file was made with fontTools 4.69 (`pip install fonttools brotli`):

    pyftsubset <family>.ttf --flavor=woff2 --output-file=<family>.woff2 \
      --layout-features+=tnum,lnum,zero,case \
      --unicodes=U+0000-00FF,U+0100-024F,U+0259,U+02B0-02FF,U+0300-036F,U+0400-045F,U+0490-0491,U+04B0-04B1,U+1E00-1EFF,U+2000-206F,U+20A0-20C0,U+2100-2122,U+2190-2199,U+2212,U+2215,U+FEFF,U+FFFD

and named `<family>.<first 12 hex digits of its SHA-256>.woff2`, so a new
file is a new name and the core can let a browser keep one for a year.
`fonts_test.go` checks the names, the licences, that `shell.css` declares
each file, and the 2 MiB budget.
