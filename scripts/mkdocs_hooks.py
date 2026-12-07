"""MkDocs hooks: build the site from the repo's own Markdown, and send links to code and to unpublished
docs (exclude_docs) to GitHub."""

import logging
import posixpath
import re
import subprocess
from pathlib import Path

from mkdocs.structure.files import File, Files

BLOB = "https://github.com/nvcnvn/rock-solid/blob/main/"
log = logging.getLogger("mkdocs.hooks")
LINK = re.compile(r"(\]\()([^)\s#]+)(#[^)\s]*)?(\))")
ITEM = re.compile(r"\s*([-*]|\d+\.) ")


def on_files(files, config):
    root = Path(config.config_file_path).parent
    tracked = subprocess.run(
        ["git", "ls-files", "README.md", "docs", "blogs"],
        cwd=root, capture_output=True, text=True, check=True,
    ).stdout.split()
    # Keep the theme's assets, which MkDocs adds before this hook; drop the placeholder docs_dir's pages.
    theme = [f for f in files if not f.abs_src_path.startswith(config.docs_dir)]
    return Files(theme + [File(p, str(root), config.site_dir, config.use_directory_urls) for p in tracked])


def on_page_markdown(markdown, page, config, files):
    root = Path(config.config_file_path).parent
    here = posixpath.dirname(page.file.src_uri)

    def published(path):
        f = files.get_file_from_path(path)
        return f is not None and not f.inclusion.is_excluded()

    def rewrite(m):
        target = m.group(2)
        if "://" in target or target.startswith(("/", "mailto:")):
            return m.group(0)
        path = posixpath.normpath(posixpath.join(here, target))
        if path.startswith("..") or published(path):
            return m.group(0)
        if published(path + "/README.md"):
            return f"{m.group(1)}{target.rstrip('/')}/README.md{m.group(3) or ''}{m.group(4)}"
        if not (root / path).exists():
            log.warning("%s links to %s, which is not in the repo", page.file.src_uri, target)
        return f"{m.group(1)}{BLOB}{path}{m.group(3) or ''}{m.group(4)}"

    return separate_lists(LINK.sub(rewrite, markdown))


def separate_lists(markdown):
    # GitHub lets a list item interrupt a paragraph, such as an item's indented continuation;
    # Python-Markdown folds the item into the paragraph unless a blank line comes first.
    out, fence, prev = [], False, ""
    for line in markdown.split("\n"):
        if line.lstrip().startswith("```"):
            fence = not fence
        elif not fence and ITEM.match(line) and prev.strip() and not ITEM.match(prev):
            out.append("")
        out.append(line)
        prev = line
    return "\n".join(out)
