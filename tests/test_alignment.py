import zipfile

import pytest
from defusedxml.common import EntitiesForbidden
from defusedxml.ElementTree import fromstring

from liseur_transcribe import alignment, cli, load, progress, server


def words(text, start=0):
    return [
        {"text": word, "start_ms": start + i * 250, "end_ms": start + i * 250 + 200}
        for i, word in enumerate(text.split())
    ]


def test_unicode_offsets_and_trailer(tmp_path, monkeypatch):
    first = "🌱 Le soleil éclairait déjà les collines."
    last = "Le ciel était bleu quand nous sommes partis."
    path = tmp_path / "book.epub"
    path.write_bytes(b"book")
    monkeypatch.setattr(
        alignment, "read_book", lambda p: ({"one.xhtml": first + "\n" + last}, None)
    )
    book = alignment.Book(path)
    cues, summary = book.align(
        words(
            "Le soleil eclairait deja les collines. "
            + last
            + " Le soleil eclairait deja les collines."
        )
    )
    assert [c["text"] for c in cues] == [first, last]
    assert cues[1]["start_offset"] == len(first) + 2
    assert cues[1]["end_ms"] == 3450
    assert summary["passage_coverage"] == 1
    assert cues[0]["words"][:2] == [[3, 5, 0, 200], [6, 12, 250, 450]]
    assert cues[1]["words"][0][0] == cues[1]["start_offset"]


def test_word_spans_skip_partial_or_estimated_matches():
    speech = words("don't stop now")
    speech[1]["estimated_end"] = True
    assert alignment.aligned_words(
        "don't stop now", 10, 0, {0: 0, 2: 2, 3: 3}, [speech[0], *speech]
    ) == [[21, 24, 500, 700]]


def test_spine_text_skips_notes():
    body = fromstring(
        '<body xmlns:epub="http://www.idpf.org/2007/ops"><p>A <i>quiet</i> morning.<span hidden="">Ignore</span></p><p>Time<aside epub:type="footnote">Note</aside> to go.</p></body>'
    )
    assert alignment.visible_text(body) == "A quiet morning.\nTime to go."


def test_recover_html_in_spine_order(tmp_path):
    path = tmp_path / "book.epub"
    with zipfile.ZipFile(path, "w") as archive:
        archive.writestr(
            "META-INF/container.xml",
            '<container><rootfile full-path="Book/package.opf"/></container>',
        )
        archive.writestr(
            "Book/package.opf",
            """
            <package><metadata><language>fr-CA</language></metadata><manifest>
              <item id="end" href="end.htm" media-type="text/html"/>
              <item id="missing" href="missing.xhtml"/>
              <item id="start" href="first%20page.xhtml#intro" media-type="application/xhtml+xml"/>
            </manifest><spine>
              <itemref idref="broken"/><itemref idref="start"/>
              <itemref idref="missing"/><itemref idref="end"/>
            </spine></package>""",
        )
        archive.writestr(
            "Book/First Page.xhtml",
            """<!DOCTYPE html SYSTEM "xhtml11.dtd">
            <html xmlns:epub="http://www.idpf.org/2007/ops"><body>
            <p>&mdash; Café&nbsp;? <!-- comment -->Oui &amp; non.</p>
            <aside epub:type="footnote">Skip</aside><p>Fin.</p></body></html>""",
        )
        archive.writestr("Book/end.htm", "<P>Un & deux<br>Trois<p hidden>Skip<p>Quatre")
    chapters, language = alignment.read_book(path)
    assert language == "fr"
    assert list(chapters.items()) == [
        ("Book/First Page.xhtml", "— Café ? Oui & non.\nFin."),
        ("Book/end.htm", "Un & deux\nTrois\nQuatre"),
    ]


def test_xhtml_entities_preserve_self_closing_tags():
    data = b'<html><body><section><span hidden=""/>&mdash; One</section><section>Two</section></body></html>'
    assert alignment.chapter_text(data) == "— One\nTwo"


@pytest.mark.parametrize("encoding", ["iso-8859-1", "unknown"])
def test_loose_html_encoding(encoding):
    data = f'<?xml version="1.0" encoding="{encoding}"?><p>Café&nbsp;!'
    assert (
        alignment.chapter_text(
            data.encode("utf-8" if encoding == "unknown" else encoding)
        )
        == "Café !"
    )


def test_recover_only_unambiguous_package(tmp_path):
    path = tmp_path / "book.epub"
    with zipfile.ZipFile(path, "w") as archive:
        archive.writestr("mimetype", "application/epub+zip")
        archive.writestr("META-INF/container.xml", "<broken>")
        archive.writestr(
            "book.opf",
            '<package><manifest><item id="c" href="ch.html"/></manifest><spine><itemref idref="c"/></spine></package>',
        )
        archive.writestr("ch.html", "<p>Recovered text")
    server.validate_epub(path)
    assert alignment.read_book(path) == ({"ch.html": "Recovered text"}, None)
    with zipfile.ZipFile(path, "a") as archive:
        archive.writestr("other.opf", "<package/>")
    with pytest.raises(ValueError, match="package document"):
        alignment.read_book(path)


def test_entity_declarations_are_still_blocked():
    with pytest.raises(EntitiesForbidden):
        alignment.chapter_text(
            b'<!DOCTYPE html [<!ENTITY x "expanded">]><html><body>&x;</body></html>'
        )


def test_shared_title_is_insufficient(tmp_path, epub):
    path = tmp_path / "book.epub"
    path.write_bytes(epub)
    with pytest.raises(alignment.Mismatch):
        alignment.Book(path).align(
            words(
                "The rain had stopped and we then had an entirely different tale about a blue whale."
            )
        )


def test_long_book_samples_before_full_transcription(tmp_path, epub, monkeypatch):
    path = tmp_path / "book.epub"
    path.write_bytes(epub)
    starts = []

    def samples(path, start, *args):
        starts.append(start)
        yield start, start + 30000, b"abc"

    class Worker:
        name = "fake"

        def __call__(self, pcm):
            return [("something", 0, 200, 0.5)]

    monkeypatch.setattr(cli.audio, "chunks", samples)
    with pytest.raises(alignment.Mismatch):
        cli.check_pair(path, 1000000, alignment.Book(path), Worker(), load.Gate(0, 0))
    assert starts == [500000, 200000, 800000]


@pytest.mark.parametrize(
    "language,expected,fail",
    [("auto", "fr", False), ("de", "de", False), (None, "fr", True)],
)
def test_retry_missing_text(tmp_path, monkeypatch, language, expected, fail):
    first = "Un matin nous sommes descendus ensemble dans la rue."
    missing = "Tout le village attendait le dernier train."
    next_line = "Les voyageurs ont ouvert leurs livres en silence."
    last = "Le train a disparu dans la nuit."
    path = tmp_path / "book.epub"
    path.write_bytes(b"book")
    chapter = f"{first}\n{missing}\n{next_line}\n{last}"
    monkeypatch.setattr(alignment, "read_book", lambda p: ({"chapter": chapter}, "fr"))
    calls = []

    class Whisper:
        name = "whisper"

        def __call__(self, pcm):
            calls.append((self.language, pcm))
            if fail:
                raise RuntimeError("model unavailable")
            return [
                (w, i * 500, i * 500 + 400, 0.9) for i, w in enumerate(missing.split())
            ]

    def clip(path, start, seconds, chapters):
        yield start, start + seconds * 1000, str(start).encode()

    monkeypatch.setattr(cli.audio, "chunks", clip)
    worker = Whisper()
    worker.language = language
    chunks = []
    for i, text in enumerate(
        [first, "The village was waiting.", next_line, "Bonus material.", last]
    ):
        start = i * 10000
        chunks.append(
            {
                "start_ms": start,
                "end_ms": start + 10000,
                "words": words(text, start),
                "engine": "parakeet",
            }
        )
    chunks[0]["words"] = words(first, 7000)
    revised, cues, summary = cli.align_chunks(
        path,
        alignment.Book(path),
        chunks,
        [worker],
        load.Gate(0, 0),
        progress.Progress("quiet"),
    )
    assert calls == [(expected, b"10000")]
    assert worker.language == language
    if fail:
        assert revised == chunks
        assert [p["text"] for p in cues] == [first, next_line, last]
        return
    assert revised[1]["engine"] == "whisper"
    assert [p["text"] for p in cues] == [first, missing, next_line, last]
    assert cues[1]["start_ms"] == 10000
    assert summary["passage_coverage"] == 1


def test_reject_retry_that_loses_an_existing_passage(tmp_path, monkeypatch):
    first = "Morning brought a warm breeze from the hills."
    missing = "A large gathering of friends waited patiently outside the door."
    last = "Soon everyone was inside the house."
    path = tmp_path / "book.epub"
    path.write_bytes(b"book")
    chapter = f"{first} {missing} {last}"
    monkeypatch.setattr(alignment, "read_book", lambda p: ({"chapter": chapter}, None))
    book = alignment.Book(path)
    chunks = [{"words": words(first + " " + last)}]
    monkeypatch.setattr(
        cli, "retry_gaps", lambda *args: {0: {"words": words(first + " " + missing)}}
    )
    result, cues, _ = cli.align_chunks(
        path, book, chunks, [], load.Gate(0, 0), progress.Progress("quiet")
    )
    assert result == chunks
    assert [p["text"] for p in cues] == [first, last]
