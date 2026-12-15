# Mermaid 12.4.1 (vendored)

`mermaid.min.js.gz` is `dist/mermaid.min.js` from the npm package, gzipped
(`gzip -9 -n`). The server sends it as is to browsers that accept gzip.

- Source: https://registry.npmjs.org/mermaid/-/mermaid-12.4.1.tgz
- npm integrity: `sha512-8uCLCSeow+N6CrNzAB54lbNFipC1DOPXZeOTeSlfvJaNUohg0A9eebmJNxs4Ik/OyEDqmF2thvyCzkwkmNnTtg==`
- SHA-256 of `mermaid.min.js`: `9b5293fd4b93ee841010d1089147c585d2a29a7f9605070d2a0d8d3c32f90820`
  (checked by `TestDiagramFrame` in `internal/server/artifacts_test.go`)
- License: MIT (`LICENSE`); bundled libraries: `THIRD_PARTY_NOTICES`

It only ever runs inside `ui/frame/diagram.html`: a frame with the CSP
`sandbox allow-scripts` (an opaque origin with no cookies, storage or access
to the page), no network access, that turns Mermaid source into SVG. The page
shows that SVG only as an image.

To update: download the new tarball, check its npm integrity, replace this
directory (new version in its name), and update the path in
`ui/frame/diagram.html` and the directory and hash in `artifacts_test.go`.
