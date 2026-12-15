import io
import zipfile

import pytest


@pytest.fixture
def epub():
    data = io.BytesIO()
    with zipfile.ZipFile(data, "w") as archive:
        archive.writestr("mimetype", "application/epub+zip")
        archive.writestr(
            "META-INF/container.xml",
            '<container><rootfiles><rootfile full-path="package.opf"/></rootfiles></container>',
        )
        archive.writestr(
            "package.opf",
            '<package><manifest><item id="c" href="ch.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="c"/></spine></package>',
        )
        archive.writestr(
            "ch.xhtml",
            "<html><body><p>The rain had stopped and the sky was clear.</p></body></html>",
        )
    return data.getvalue()
