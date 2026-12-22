# Publishing the synthetic village

The **Publish Observatory demo** workflow runs `npm run build:demo` on
`main` when the browser assets, builder or publication workflow change.
It copies only the eight static demo files from `dist/olympus/` to the root
of `gh-pages`, preserves other files including `CNAME`, and verifies that
GitHub Pages built the expected commit. To retry, run the workflow manually
on `main`. An unchanged bundle creates no new commit.

Pull requests run the publisher against a temporary Git remote and a simulated
Pages API. To run that check locally, use
`sh scripts/publish-observatory-demo.test.sh` with Git and jq installed.
