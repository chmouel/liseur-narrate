"""Align timed speech to canonical EPUB text in reading order."""

import hashlib
import os
import posixpath
import re
import tempfile
import unicodedata
import zipfile
import zlib
from bisect import bisect_left
from difflib import SequenceMatcher
from html.entities import entitydefs
from itertools import pairwise
from urllib.parse import unquote, urlsplit
from xml.etree.ElementTree import ParseError

import html5lib
from defusedxml.ElementTree import DefusedXMLParser, fromstring

from .transcript import write_line

BLOCKS = {
    "p",
    "li",
    "div",
    "br",
    "h1",
    "h2",
    "h3",
    "h4",
    "h5",
    "h6",
    "section",
    "article",
    "blockquote",
    "pre",
    "dt",
    "dd",
    "td",
    "th",
    "figcaption",
}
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

    stack = [(body, False)]
    while stack:
        el, closing = stack.pop()
        name = el.tag.split("}")[-1].lower() if isinstance(el.tag, str) else None
        if closing:
            if name in BLOCKS:
                flush()
            pending.append(el.tail or "")
            continue
        roles = el.get(
            "{http://www.idpf.org/2007/ops}type", el.get("epub:type", "")
        ).split()
        if (
            name in {None, "head", "script", "style", "template"}
            or "hidden" in el.attrib
            or el.get("aria-hidden") == "true"
            or NOTES.intersection(roles)
        ):
            pending.append(el.tail or "")
            continue
        if name in BLOCKS:
            flush()
        pending.append(el.text or "")
        stack.append((el, True))
        stack.extend((child, False) for child in reversed(el))

    flush()
    return "\n".join(blocks)


def chapter_text(data):
    try:
        # Let Expat report undeclared names to ElementTree's local table.
        # External resources and document-defined entities remain forbidden.
        parser = DefusedXMLParser()
        parser.parser.UseForeignDTD(True)
        parser.entity.update(entitydefs)
        parser.feed(data)
        root = parser.close()
    except (ParseError, LookupError):
        pass
    else:
        body = root.find(".//{*}body")
        if body is not None:
            return visible_text(body)

    # Older EPUBs often rely on XHTML DTD entities or contain loose HTML.
    declaration = re.match(
        rb"""\s*<\?xml\s+[^?]*?encoding\s*=\s*["']([\w.-]+)""", data, re.IGNORECASE
    )
    encoding = declaration[1].decode("ascii") if declaration else None
    root = html5lib.parse(
        data, likely_encoding=encoding, default_encoding="utf-8", useChardet=False
    )
    body = root.find(".//{*}body")
    return visible_text(body) if body is not None else ""


class EpubArchive:
    def __init__(self, book):
        self.book = book
        self.remaining = 32 << 20
        self.aliases = {}
        for name in book.namelist():
            key = self.key(name)
            self.aliases[key] = None if key in self.aliases else name

    @staticmethod
    def key(name):
        path = posixpath.normpath(name.replace("\\", "/")).lstrip("/")
        return unicodedata.normalize("NFC", path).casefold()

    def resolve(self, name):
        try:
            return self.book.getinfo(name).filename
        except KeyError:
            return self.aliases.get(self.key(name))

    def read(self, href):
        size = self.book.getinfo(href).file_size
        self.remaining -= size
        if size > 8 << 20 or self.remaining < 0:
            raise ValueError("EPUB text exceeds size limit")
        try:
            return self.book.read(href)
        except (zipfile.BadZipFile, RuntimeError, zlib.error, EOFError) as exc:
            raise ValueError(f"Cannot read EPUB entry {href!r}: {exc}") from exc

    def package(self):
        container = self.resolve("META-INF/container.xml")
        if container:
            try:
                root = fromstring(self.read(container))
            except (ParseError, LookupError):
                pass
            else:
                for entry in root.findall(".//{*}rootfile"):
                    name = entry.get("full-path", "").strip()
                    opf = self.resolve(name) or self.resolve(unquote(name))
                    if opf:
                        return opf
        # A single package is unambiguous even if the container is damaged.
        candidates = [n for n in self.book.namelist() if n.lower().endswith(".opf")]
        if len(candidates) == 1:
            return candidates[0]
        raise ValueError("Cannot identify the EPUB package document")


def read_book(path):
    chapters = {}
    try:
        with zipfile.ZipFile(path) as book:
            archive = EpubArchive(book)
            opf = archive.package()
            try:
                package = fromstring(archive.read(opf))
            except (ParseError, LookupError) as e:
                raise ValueError(f"Invalid EPUB package {opf!r}: {e}") from e
            language = package.findtext("./{*}metadata/{*}language", "").strip()
            language = language.split("-")[0].lower()
            base = posixpath.dirname(opf.replace("\\", "/"))
            items = {
                i.get("id"): i
                for i in package.findall("./{*}manifest/{*}item")
                if i.get("id")
            }
            for ref in package.findall("./{*}spine/{*}itemref"):
                item = items.get(ref.get("idref"))
                if item is None or ref.get("linear", "").lower() == "no":
                    continue
                try:
                    link = urlsplit(item.get("href", "").strip().replace("\\", "/"))
                except ValueError:
                    continue
                if link.scheme or link.netloc or not link.path:
                    continue
                media = item.get("media-type", "").split(";")[0].strip().lower()
                if media not in {
                    "application/xhtml+xml",
                    "text/html",
                } and not link.path.lower().endswith((".html", ".htm", ".xhtml")):
                    continue
                target = unquote(link.path).replace("\\", "/")
                href = archive.resolve(
                    posixpath.normpath(posixpath.join(base, target)).lstrip("/")
                )
                if not href or href in chapters:
                    continue
                chapters[href] = chapter_text(archive.read(href))
    except zipfile.BadZipFile as e:
        raise ValueError("Invalid or damaged EPUB archive") from e
    if not any(chapters.values()):
        raise ValueError("EPUB has no readable chapters")
    return chapters, language if re.fullmatch("[a-z]{2,3}", language) else None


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


def aligned_words(quote, start, first, mapped, stamps):
    """Emit only complete printed words matched to one unambiguous speech stamp."""
    result = []
    index = first
    offset = start
    for part in quote.split(" "):
        end = offset + len(part.encode("utf-16-le")) // 2
        keys = tokens(part)
        limit = index + len(keys)
        if keys and index in mapped:
            j = mapped[index]
            stamp = stamps[j]
            if (
                not stamp.get("estimated_end")
                and tokens(stamp["text"]) == keys
                and all(
                    mapped.get(i) == j + i - index and stamps[mapped[i]] is stamp
                    for i in range(index, limit)
                )
                and (not result or result[-1][3] <= stamp["start_ms"])
                and stamp["end_ms"] > stamp["start_ms"]
            ):
                result.append([offset, end, stamp["start_ms"], stamp["end_ms"]])
        index = limit
        offset = end + 1
    return result


class Book:
    def __init__(self, path):
        with path.open("rb") as f:
            self.digest = hashlib.file_digest(f, "sha256").hexdigest()
        self.words = []
        self.passages = []
        chapters, self.language = read_book(path)
        for href, text in chapters.items():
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
                    "words": aligned_words(quote, start, a, mapped, stamps),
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

    def retry_ranges(self, chunks, cues):
        # A pause or bonus recording alone is not evidence of missed text.
        bounds = {(h, start): (a, b) for a, b, h, start, _, _ in self.passages}
        ends = [c["end_ms"] for c in chunks]
        ranges = {}
        for prev, following in pairwise(cues):
            start, end = prev["end_ms"], following["start_ms"]
            if end - start < 8000:
                continue
            a = bounds[prev["href"], prev["start_offset"]][1]
            b = bounds[following["href"], following["start_offset"]][0]
            if b - a < N:
                continue
            i = bisect_left(ends, start + 5000)
            while i < len(chunks) and chunks[i]["start_ms"] <= end - 5000:
                ranges.setdefault(i, []).append((a, b))
                i += 1
        return ranges

    def gap_matches(self, chunk, ranges):
        speech = tokens(" ".join(w["text"] for w in chunk["words"]))
        hits = {self.index.get(key) for key in phrases(speech)} - {None}
        return sum(any(a <= i < b for a, b in ranges) for i in hits)


def publish(header, chunks, cues, output):
    with tempfile.NamedTemporaryFile(dir=output.parent) as tmp:
        write_line(tmp, header)
        i = 0
        for chunk in chunks:
            start = i
            while i < len(cues) and cues[i]["start_ms"] < chunk["end_ms"]:
                i += 1
            chunk["passages"] = cues[start:i]
            write_line(tmp, chunk)
        os.link(tmp.name, output)
