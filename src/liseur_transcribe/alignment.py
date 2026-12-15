"""Align timed speech to canonical EPUB text in reading order."""

import hashlib
import json
import os
import posixpath
import re
import tempfile
import unicodedata
import zipfile
from bisect import bisect_left
from difflib import SequenceMatcher
from urllib.parse import unquote, urlsplit
from xml.etree.ElementTree import ParseError

from defusedxml.ElementTree import fromstring

from .transcript import write_line

BLOCKS = {"p", "li", "div", "br", "h1", "h2", "h3", "h4", "h5", "h6"}
NOTES = {"footnote", "endnote", "noteref"}
N = 5


class Mismatch(ValueError):
    """The recording and text lack enough ordered matches to publish."""


def visible_text(body):
    blocks, pending = [], []

    def flush():
        block = " ".join(unicodedata.normalize("NFC", "".join(pending)).split())
        if block:
            blocks.append(block)
        pending.clear()

    def walk(el):
        name = el.tag.split("}")[-1]
        roles = el.get("{http://www.idpf.org/2007/ops}type", "").split()
        if (
            name in {"head", "script", "style", "template"}
            or "hidden" in el.attrib
            or el.get("aria-hidden") == "true"
            or NOTES.intersection(roles)
        ):
            return
        if name in BLOCKS:
            flush()
        pending.append(el.text or "")
        for child in el:
            walk(child)
            pending.append(child.tail or "")
        if name in BLOCKS:
            flush()

    walk(body)
    flush()
    return "\n".join(blocks)


def read_book(path):
    chapters = {}
    remaining = 32 << 20
    try:
        with zipfile.ZipFile(path) as book:

            def xml(href):
                nonlocal remaining
                size = book.getinfo(href).file_size
                remaining -= size
                if size > 8 << 20 or remaining < 0:
                    raise ValueError("EPUB text exceeds size limit")
                return fromstring(book.read(href))

            container = xml("META-INF/container.xml")
            opf = container.findall(".//{*}rootfile")[0].attrib["full-path"]
            package = xml(opf)
            items = {
                i.attrib["id"]: i for i in package.findall("./{*}manifest/{*}item")
            }
            for ref in package.findall("./{*}spine/{*}itemref"):
                item = items[ref.attrib["idref"]]
                if (
                    item.get("media-type") != "application/xhtml+xml"
                    or ref.get("linear") == "no"
                ):
                    continue
                link = urlsplit(item.attrib["href"])
                if link.scheme or link.netloc:
                    continue
                href = posixpath.normpath(
                    posixpath.join(posixpath.dirname(opf), unquote(link.path))
                )
                if href in chapters:
                    continue
                body = xml(href).find(".//{*}body")
                if body is not None:
                    chapters[href] = visible_text(body)
    except (zipfile.BadZipFile, ParseError, KeyError, IndexError, RuntimeError) as e:
        raise ValueError("Invalid EPUB reading order or XHTML") from e
    if not any(chapters.values()):
        raise ValueError("EPUB has no readable chapters")
    return chapters


def tokens(text):
    folded = unicodedata.normalize("NFKD", text.casefold())
    return re.findall(
        r"[^\W_]+", "".join(c for c in folded if not unicodedata.combining(c))
    )


def spans(text):
    # Offsets are UTF-16 code units within the normalized chapter, as in a browser.
    last = offset = 0
    for part in re.finditer(r".+?(?:[.!?…][»”’\"]*(?=\s|$)|(?=\n|$))", text):
        quote = part.group().strip()
        if not quote:
            continue
        start = text.index(quote, part.start(), part.end())
        offset += len(text[last:start].encode("utf-16-le")) // 2
        end = offset + len(quote.encode("utf-16-le")) // 2
        yield offset, end, quote
        offset, last = end, start + len(quote)


def phrases(words):
    return zip(*(words[i:] for i in range(N)))


def matches(index, book, speech):
    # Longest increasing chain of unique book phrases. A repeated trailer
    # cannot move the playhead back to the opening chapter.
    ends, paths = [], []
    for j, key in enumerate(phrases(speech)):
        i = index.get(key)
        if i is None:
            continue
        k = bisect_left(ends, i)
        if k < len(ends) and ends[k] == i:
            continue
        node = (i, j, paths[k - 1] if k else None)
        if k == len(ends):
            ends.append(i)
            paths.append(node)
        else:
            ends[k], paths[k] = i, node
    chain = []
    node = paths[-1] if paths else None
    while node:
        i, j, node = node
        chain.append((i, j))
    mapped = {}
    a = b = 0
    for i, j in reversed(chain):
        if i < a or j < b:
            if i - a == j - b:
                mapped[i + N - 1] = j + N - 1
                a, b = i + N, j + N
            continue
        if max(i - a, j - b) <= 100:
            local = SequenceMatcher(None, book[a:i], speech[b:j], autojunk=False)
            for x, y, n in local.get_matching_blocks():
                for h in range(n):
                    mapped[a + x + h] = b + y + h
        for h in range(N):
            mapped[i + h] = j + h
        a, b = i + N, j + N
    return mapped, sorted(i for i, _ in chain)


class Book:
    def __init__(self, path):
        with path.open("rb") as f:
            self.digest = hashlib.file_digest(f, "sha256").hexdigest()
        self.words = []
        self.passages = []
        for href, text in read_book(path).items():
            for start, end, quote in spans(text):
                a = len(self.words)
                self.words.extend(tokens(quote))
                b = len(self.words)
                if b > 600000:
                    raise ValueError("EPUB exceeds 600,000 tokens")
                if b > a:
                    self.passages.append((a, b, href, start, end, quote))
        self.index = {}
        for i, key in enumerate(phrases(self.words)):
            self.index[key] = None if key in self.index else i
        if not self.index:
            raise Mismatch("Too little EPUB text to verify the recording")

    def align(self, words):
        speech, stamps = [], []
        for w in words:
            for t in tokens(w["text"]):
                speech.append(t)
                stamps.append(w)
        mapped, anchors = matches(self.index, self.words, speech)
        text_ratio = len(mapped) / len(self.words)
        speech_ratio = len(mapped) / max(1, len(speech))
        if min(text_ratio, speech_ratio) < 0.5:
            raise Mismatch(
                f"EPUB/M4B mismatch: {text_ratio:.1%} of text and {speech_ratio:.1%} of speech matched"
            )
        cues = []
        covered = 0
        for a, b, href, start, end, quote in self.passages:
            hits = [mapped[i] for i in range(a, b) if i in mapped]
            if (
                not hits
                or not anchors[
                    bisect_left(anchors, a - 12) : bisect_left(anchors, b + 8)
                ]
            ):
                continue
            left, right = hits[0], hits[-1]
            score = len(hits) / max(b - a, right - left + 1)
            if score < 0.55 or (b - a < 4 and len(hits) != b - a):
                continue
            t0, t1 = stamps[left]["start_ms"], stamps[right]["end_ms"]
            if cues and t0 < cues[-1]["end_ms"]:
                continue
            if any(
                stamps[i]["start_ms"] - stamps[i - 1]["end_ms"] > 3500
                for i in range(left + 1, right + 1)
            ):
                continue
            cues.append(
                {
                    "href": href,
                    "start_offset": start,
                    "end_offset": end,
                    "text": quote,
                    "start_ms": t0,
                    "end_ms": t1,
                    "match": round(score, 4),
                }
            )
            covered += b - a
        if not cues:
            raise Mismatch("No verifiable EPUB passages")
        return cues, {
            "matched_text": round(text_ratio, 4),
            "matched_speech": round(speech_ratio, 4),
            "passage_coverage": round(covered / len(self.words), 4),
            "passages": len(cues),
        }


def publish(book, checkpoint, output):
    checkpoint.seek(0)
    header = json.loads(next(checkpoint))
    cues, summary = book.align(
        w for line in checkpoint for w in json.loads(line)["words"]
    )
    header["alignment"] = summary
    checkpoint.seek(0)
    next(checkpoint)
    with tempfile.NamedTemporaryFile(dir=output.parent) as tmp:
        write_line(tmp, header)
        i = 0
        for line in checkpoint:
            chunk = json.loads(line)
            start = i
            while i < len(cues) and cues[i]["start_ms"] < chunk["end_ms"]:
                i += 1
            chunk["passages"] = cues[start:i]
            write_line(tmp, chunk)
        os.link(tmp.name, output)
    return summary
