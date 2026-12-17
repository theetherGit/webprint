package main

// Some systems send a print job as page images (PWG Raster) instead of a PDF.
// The print server takes PDF, so those pages are wrapped into one: each page
// becomes a compressed image that fills its sheet.

import (
	"bufio"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	rasterSync       = "RaS2"
	rasterHeaderSize = 1796
	rasterMaxSide    = 40000 // pixels; far beyond any sheet at the resolutions offered
	rasterMaxPages   = 5000
)

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

var errRaster = errors.New("the page images in this job are damaged or in a form this helper does not read")

// rasterToPDF reads a PWG Raster stream and writes a PDF. It works a line at
// a time, so a long job does not have to fit in memory.
func rasterToPDF(in io.Reader, out io.Writer) (pages int, err error) {
	r := bufio.NewReaderSize(in, 1<<16)
	sync := make([]byte, 4)
	if _, err := io.ReadFull(r, sync); err != nil || string(sync) != rasterSync {
		return 0, errRaster
	}
	bw := bufio.NewWriterSize(out, 1<<16)
	w := &countWriter{w: bw}
	offsets := map[int]int64{} // object number -> where it starts
	obj := func(n int) { offsets[n] = w.n; fmt.Fprintf(w, "%d 0 obj\n", n) }
	fmt.Fprint(w, "%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")

	// objects: 1 catalog, 2 page list, then four per page
	header := make([]byte, rasterHeaderSize)
	for {
		if _, err := io.ReadFull(r, header); err == io.EOF {
			break
		} else if err != nil {
			return pages, errRaster
		}
		if pages++; pages > rasterMaxPages {
			return pages, errRaster
		}
		field := func(at int) int { return int(binary.BigEndian.Uint32(header[at:])) }
		xres, yres := field(276), field(280)
		width, height := field(372), field(376)
		bitsPerPixel, bytesPerLine, colourSpace := field(388), field(392), field(400)
		if width < 1 || height < 1 || width > rasterMaxSide || height > rasterMaxSide ||
			bytesPerLine != (width*bitsPerPixel+7)/8 {
			return pages, errRaster
		}
		// 18 sGray, 0 gray, 3 black ink; 19 sRGB, 1 RGB, 20 Adobe RGB
		space, bits, decode := "/DeviceGray", 8, ""
		switch {
		case bitsPerPixel == 24 && (colourSpace == 19 || colourSpace == 1 || colourSpace == 20):
			space = "/DeviceRGB"
		case bitsPerPixel == 8 && (colourSpace == 18 || colourSpace == 0):
		case bitsPerPixel == 8 && colourSpace == 3:
			decode = " /Decode [1 0]" // the numbers are ink, so 0 is white
		case bitsPerPixel == 1 && colourSpace == 3:
			bits, decode = 1, " /Decode [1 0]"
		case bitsPerPixel == 1 && (colourSpace == 18 || colourSpace == 0):
			bits = 1
		default:
			return pages, fmt.Errorf("page images with %d bits per pixel in colour space %d are not supported", bitsPerPixel, colourSpace)
		}
		pw, ph := float64(field(352)), float64(field(356)) // sheet size in points
		if xres > 0 && yres > 0 {
			pw, ph = float64(width)*72/float64(xres), float64(height)*72/float64(yres)
		}
		if pw <= 0 || ph <= 0 {
			return pages, errRaster
		}

		base := 3 + 4*(pages-1) // page, its content, its image, the image's length
		obj(base)
		fmt.Fprintf(w, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Resources << /XObject << /Im0 %d 0 R >> >> /Contents %d 0 R >>\nendobj\n", pw, ph, base+2, base+1)
		content := fmt.Sprintf("q %.2f 0 0 %.2f 0 0 cm /Im0 Do Q", pw, ph)
		obj(base + 1)
		fmt.Fprintf(w, "<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(content), content)
		obj(base + 2)
		fmt.Fprintf(w, "<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace %s /BitsPerComponent %d%s /Filter /FlateDecode /Length %d 0 R >>\nstream\n",
			width, height, space, bits, decode, base+3)
		start := w.n
		zw := zlib.NewWriter(w)
		if err := unpackPage(r, zw, height, bytesPerLine, max(1, bitsPerPixel/8)); err != nil {
			return pages, err
		}
		if err := zw.Close(); err != nil {
			return pages, err
		}
		length := w.n - start
		fmt.Fprint(w, "\nendstream\nendobj\n")
		obj(base + 3)
		fmt.Fprintf(w, "%d\nendobj\n", length)
	}
	if pages == 0 {
		return 0, errRaster
	}

	obj(2)
	fmt.Fprint(w, "<< /Type /Pages /Kids [")
	for p := 0; p < pages; p++ {
		fmt.Fprintf(w, "%d 0 R ", 3+4*p)
	}
	fmt.Fprintf(w, "] /Count %d >>\nendobj\n", pages)
	obj(1)
	fmt.Fprint(w, "<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")

	count := 3 + 4*pages
	xref := w.n
	fmt.Fprintf(w, "xref\n0 %d\n0000000000 65535 f \n", count)
	for n := 1; n < count; n++ {
		fmt.Fprintf(w, "%010d 00000 n \n", offsets[n])
	}
	fmt.Fprintf(w, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", count, xref)
	return pages, bw.Flush()
}

// unpackPage undoes the run-length packing of one page: each line starts with
// how many times it repeats, then runs of repeated or literal pixels.
func unpackPage(r *bufio.Reader, out io.Writer, height, bytesPerLine, unit int) error {
	line := make([]byte, bytesPerLine)
	pixel := make([]byte, unit)
	for y := 0; y < height; {
		again, err := r.ReadByte()
		if err != nil {
			return errRaster
		}
		for x := 0; x < bytesPerLine; {
			c, err := r.ReadByte()
			if err != nil {
				return errRaster
			}
			if c <= 127 { // the next pixel, c+1 times
				n := (int(c) + 1) * unit
				if _, err := io.ReadFull(r, pixel); err != nil || x+n > bytesPerLine {
					return errRaster
				}
				for end := x + n; x < end; x += unit {
					copy(line[x:], pixel)
				}
			} else { // 257-c pixels as they are
				n := (257 - int(c)) * unit
				if x+n > bytesPerLine {
					return errRaster
				}
				if _, err := io.ReadFull(r, line[x:x+n]); err != nil {
					return errRaster
				}
				x += n
			}
		}
		for i := 0; i <= int(again) && y < height; i++ {
			if _, err := out.Write(line); err != nil {
				return err
			}
			y++
		}
	}
	return nil
}
