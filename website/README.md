# purelb.io

The source of [purelb.io](https://purelb.io): the PureLB documentation, built
with [Hugo](https://gohugo.io/) (the **extended** edition) and the
[hugo-book](https://github.com/alex-shpak/hugo-book) theme.

## Building locally

The theme is a git submodule. Fetch it once:

```sh
git submodule update --init website/themes/hugo-book
```

Then serve the site with live reload, from this directory:

```sh
cd website
hugo server
```

and open http://localhost:1313/. `hugo --gc` builds the static site into
`public/` and prints any `REF_NOT_FOUND` error for a broken `relref`.

## Layout

- `content/_index.md` is the home page.
- `content/docs/` holds the sections, in sidebar order: Getting Started,
  Concepts, Configuration, Operations, Reference, Upgrade & Migration.
  Each page is a directory with an `_index.md`; `weight` in its front matter
  sets its place in the sidebar.
- When a page moves, add its old path to `aliases:` in its front matter so
  existing links keep working.
- `static/charts/index.yaml` is the Helm repository index. Release CI writes
  it; don't edit it by hand.

The live site is built from the latest release, not from `main`: see
"The website publishes the latest release, not main" in
[RELEASING.md](../RELEASING.md).
