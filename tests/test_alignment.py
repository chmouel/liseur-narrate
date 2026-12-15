import zipfile

import pytest
from defusedxml.common import EntitiesForbidden
from defusedxml.ElementTree import fromstring

from liseur_transcribe import alignment, cli, load, server


def words(text):
    return [
        {"text": word, "start_ms": i * 250, "end_ms": i * 250 + 200}
        for i, word in enumerate(text.split())
    ]


def test_unicode_offsets_and_trailer(tmp_path, monkeypatch):
    first = "🌱 Le soleil éclairait déjà les collines."
    last = "Le ciel était bleu quand nous sommes partis."
    path = tmp_path / "book.epub"
    path.write_bytes(b"book")
    monkeypatch.setattr(
        alignment, "read_book", lambda p: {"one.xhtml": first + "\n" + last}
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
            <package><manifest>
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
    assert list(alignment.read_book(path).items()) == [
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
    assert alignment.read_book(path) == {"ch.html": "Recovered text"}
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
