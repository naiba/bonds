# vCard codec compatibility patches

Base: github.com/emersion/go-vcard v0.1.0 (MIT; original LICENSE retained).
All original production and test files are included. Only card.go, decoder.go, decoder_test.go,
encoder.go, encoder_test.go, go.mod, go.sum and the added organization.go,
media_uri.go, telephone.go and their tests differ from that base.

The original decoder unescapes backslashes before a caller can distinguish a
literal semicolon from a component separator. The encoder also lacks component
escaping. Application-only splitting cannot recover that lost information.

For N, ADR and ORG the decoder records the byte offsets of quoted-printable
=3B and =2C octets. It decodes the entire field before checking separators and
backslashes. A UTF-16LE semicolon needs two bytes, and a Shift_JIS trail
byte can look like a backslash on the wire. When either escape occurs, the decoder
maps each candidate separator back to its source bytes to distinguish
literal separators from data. Empty components still occupy a position.
Field.Value retains the flat representation. Private metadata preserves
ambiguous boundaries until the caller replaces the value. The encoder
escapes each component individually. For N and ADR, ListSeparators
and SetListSeparators preserve the distinction between a list of values
and text containing commas. Only components with lists need comma roles.
A changed component becomes literal text. ORG remains single-valued. Name.ComponentCount lets device
updates distinguish omitted trailing components from explicit blanks.

The encoder also preserves commas in URI values, using explicit VALUE first and
then the property default for the card version (RFC 6350 for v4; SOURCE/URL
and RFC 4770 IMPP for v3). In particular, v4 PHOTO defaults to URI even without
VALUE=uri, while v3 PHOTO retains its existing binary encoding. Explicit
VALUE=text selects text during serialization. During decoding, v4 PHOTO,
LOGO and SOUND require URI values. Keep compatibility with typed v2.1
BASE64 properties on mixed-version cards. The v3 ENCODING=b form cannot
stand in for a v4 URI. Older media properties can carry inline binary
data. Their data URIs still require intact payloads. Applying TEXT
escaping to a data URI produces `data:image/png;base64\,` and breaks vCard 4.0
photos in clients that follow RFC 6350's URI value grammar. CR, LF and backslash
are percent-encoded to avoid introducing content lines. TEXT normalizes CRLF, CR and LF to one logical
line break each. Plain and structured text accept both `\n` and `\N` in
one pass so an escaped backslash before N stays literal. The wire
encoder escapes each break as `\n`.
EncodeRevision preserves the historical bytes for receipt comparison.

The decoder reads each parameter value with its own quoting and delimiters.
It rejects incomplete properties because skipping one can erase a birthday
or make two different cards compare equal. SingleCardBody enforces one
resource for CardDAV replacements while file imports can read multiple cards.
Groups, property names and parameter names must be complete tokens. For vCard
2.1 the decoder consumes quoted-printable soft breaks and BASE64 continuation
lines within the declared property. Soft breaks can precede free text such
as a URL or a time. A property-like prefix alone is valid text after a soft
break. After a soft break, BEGIN:VCARD can be text in a single 2.1
card. A separate version declaration identifies the next card even when
it follows other properties. If the unfinished card has no version,
a repeated FN, N or UID across the marker identifies separate contacts.
A VERSION immediately after BEGIN followed by another name also starts
a new contact, including a switch between FN and N. A single name with
a late VERSION can still belong to the continued card.
END:VCARD inside the payload is text when a
later line closes the same card. A real boundary, a lost VERSION
declaration or a complete BDAY
date or date-time remains a truncation error. A date prefix followed
by prose, such as `BDAY:19920411Tomorrow`, belongs to the continued
text. For a literal line indistinguishable from a complete birthday,
escaping the colon as =3A resolves the ambiguity.
Version 2.1 accepts bare QUOTED-PRINTABLE, BASE64, B, 7BIT and 8BIT
as ENCODING values for framing and decoding. Explicit TYPE values
retain their original meaning. Transfer declarations must be unambiguous.
Validate the whole encoded
value, including escapes and final padding, and preserve binary data as
base64. Decode 2.1 Base64 contact text before charset conversion and
component parsing. Reject unsupported transfers on these text properties
in later versions so an encoded payload cannot replace contact data.
TEL and BDAY retain their separate validation and import policies.
The decoder buffers physical lines for one card so VERSION can follow a
legacy transfer. It distinguishes bare type names from incomplete reserved
parameters. After transfer decoding it converts declared text charsets using
the application's existing golang.org/x/text version (Go 1.26 minimum).
The input CHARSET stays in Params for VERSION and revision checks.
The encoder labels converted text as UTF-8. Malformed text fails the
card before database writes. Binary values bypass
text conversion. PHOTO, LOGO and SOUND declarations must agree with the
actual transfer. IrMC 2.1 SOUND with the sole type X-IRMC-N supports
phonetic text, including quoted-printable and charset conversion. In 2.1 an explicit INLINE uses the same transfer checks as an implicit
inline value. CID and CONTENT-ID can refer to a separate MIME body part.

Input failures other than EOF are terminal. Decode returns a ReadError
that wraps the underlying error and keeps it on subsequent calls. This
also applies to single-resource lookahead. File import rolls back the
batch on a read failure and can still skip individual malformed cards.

Check the entire VALUE declaration before selecting a representation.
ValueError identifies the rejected property throughout transfer decoding,
text conversion and representation validation so file import rolls back
the batch for corrupt telephone and birthday values. Ambiguous or
unsupported transfer declarations remain card-level errors.
The decoder and encoder share the version-specific URI defaults.
For a v3 URL with an escaped scheme separator, validate and emit the
plain separator while retaining the source value for comparison.
For cid references, check the content ID after one round of percent
decoding. URI validation checks the scheme and raw escapes
before text unescaping or field filtering. In data URIs only literal
delimiters identify parameters and a final base64 flag. Decoding the
payload once preserves plus signs. Validation keeps the original URI
for revision comparisons and never fetches external resources. The encoder
quotes parameter values containing colons or semicolons.
Keep RFC 2739 calendar references in the v3 URI defaults. In v4,
check the URI after the CLIENTPIDMAP identifier and each GEO or AUTHOR
parameter before accepting the card. CONTACT-URI, ORG-DIRECTORY
(RFC 6715) and SOCIALPROFILE default to URI. SOCIALPROFILE also
allows explicit text. Preserve URI punctuation on output. A content ID
can contain quoted words within its local part (RFC 2392 and RFC 822). Only an unquoted @
separates the domain. Preserve quoted pairs in v2.1 bracketed
addresses without applying TEXT escaping or URI decoding. Only
the IPv6 address label is case insensitive.

Each Params entry contains decoded elements. In v4, quote each element
containing a comma, colon or semicolon and separate elements with commas
(RFC 6350). Apply RFC 6868 caret encoding once, after identifying element
boundaries on input. Backslashes are literal in ordinary quoted values.
Quote a trailing backslash on output to distinguish it from an old
unquoted escaped comma. Continue accepting legacy unquoted escaped
quotes and commas. A quoted TYPE list splits at commas, except for the
escaped commas of nonstandard single contact labels. Versions 2.1 and
3.0 retain backslash escaping and literal caret sequences.

EncodeRevision retains the historical spelling of parameters exclusively
for matching pending CardDAV receipts. The public wire representation
may change without changing the identity of an outstanding edit.

Some character decoders replace malformed input with U+FFFD. When the
decoded field contains this character, verify its source at each character
boundary after transfer decoding. An actual U+FFFD is valid even if other
characters have multiple valid encodings.

TelephoneSubscriber validates the RFC 3966 number and parameters before
generic URI fragment checks. Local dial strings may contain multiple
number signs and require a phone context. The application stores the
subscriber and its parameters without the scheme.

Remove this local replacement when upstream provides equivalent component-aware
N, ADR and ORG handling, URI encoding and complete property, parameter, charset and
resource decoding. Keep the codec, import, subscription and HTTP regression tests
when upgrading. Run this module's upstream and added tests
with `go test ./...`, as well as the application's dual-database vCard/DAV suites.
