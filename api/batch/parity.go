package batch

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"

	"fd-api/cache"
)

const float32ExpMask = 0x7f800000

// CanaryItem pairs one deterministic canary text with its canonical SHA-256 hex digest.
type CanaryItem struct {
	Digest string
	Text   string
}

var canaryCorpus = []string{
	"Гражданский кодекс Российской Федерации, статья 309: обязательства должны исполняться надлежащим образом.",
	"Неустойкой признается определенная законом или договором денежная сумма, которую должник обязан уплатить кредитору.",
	"Срок исковой давности составляет три года со дня, когда лицо узнало о нарушении своего права.",
	"Договор считается заключенным, если между сторонами достигнуто соглашение по всем существенным условиям.",
	"Односторонний отказ от исполнения обязательства не допускается, за исключением случаев, предусмотренных законом.",
	"Исполнение обязательств может обеспечиваться неустойкой, залогом, удержанием, поручительством и независимой гарантией.",
	"Вред, причиненный личности или имуществу гражданина, подлежит возмещению в полном объеме лицом, причинившим вред.",
	"Арбитражный суд оценивает доказательства по своему внутреннему убеждению, основанному на всестороннем исследовании.",
	"Постановление Пленума Верховного Суда РФ от 24.03.2016 № 7 о применении положений об ответственности за нарушение обязательств.",
	"При просрочке поставки товара поставщик уплачивает пеню в размере 0,1% от стоимости недопоставленного товара за каждый день.",
	"Лицо, не исполнившее обязательство при осуществлении предпринимательской деятельности, несет ответственность без вины.",
	"Сделка, не соответствующая требованиям закона или иных правовых актов, является оспоримой, если из закона не следует иное.",
	"Арендодатель обязан предоставить арендатору имущество в состоянии, соответствующем условиям договора аренды.",
	"Подрядчик обязуется выполнить по заданию заказчика определенную работу и сдать ее результат в установленный срок.",
	"Убытки включают реальный ущерб и упущенную выгоду, которую лицо получило бы при обычных условиях гражданского оборота.",
	"Досудебный порядок урегулирования спора считается соблюденным по истечении тридцати календарных дней со дня направления претензии.",
	"Short English legal clause: force majeure relieves non-performance while the impediment persists.",
	"Mixed RU/EN: API rate limit 100 req/min, SLA 99.95%, ISO-8601 timestamp 2026-12-15T00:00:00Z.",
	"Числа и символы: § 12, ст. 395 ГК РФ, 1 250 000,50 руб., пп. «а» ч. 2 ст. 450.1.",
	"Trailing whitespace parity check   ",
	"Trailing newline parity check\n",
	"Multi-line clause:\n1. Первое условие.\n2. Второе условие.\n3. Третье условие.",
	"Короткий запрос",
	"возмещение убытков при расторжении договора подряда",
	"признание сделки недействительной по основаниям мнимости и притворности",
	"взыскание процентов за пользование чужими денежными средствами по статье 395 ГК РФ",
	"субсидиарная ответственность контролирующих должника лиц в деле о банкротстве",
	"обеспечительные меры в арбитражном процессе: критерии соразмерности и встречного обеспечения",
	"переход права собственности на недвижимое имущество с момента государственной регистрации",
	"нарушение исключительных прав на программу для ЭВМ и расчет компенсации",
	"налоговая выгода признается необоснованной при отсутствии деловой цели хозяйственной операции",
	"трудовой договор подлежит расторжению по инициативе работника с предупреждением за две недели",
}

// CanaryTexts returns the deterministic 32-item golden canary suite used to
// verify numerical vector parity between local TEI and any external GPU worker.
func CanaryTexts() []CanaryItem {
	out := make([]CanaryItem, len(canaryCorpus))
	for i, text := range canaryCorpus {
		out[i] = CanaryItem{
			Digest: DigestHex(text),
			Text:   text,
		}
	}
	return out
}

// DigestHex returns the canonical 64-char lowercase hex SHA-256 digest of text,
// matching cache.TextDigest.
func DigestHex(text string) string {
	d := cache.TextDigest(text)
	return hex.EncodeToString(d[:])
}

// DecodeBase64Vector strictly decodes a base64-encoded 1024-dimensional
// little-endian IEEE-754 float32 vector and rejects wrong dimensions or NaN/Inf.
func DecodeBase64Vector(b64 string) ([]float32, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("invalid base64 embedding: %w", err)
	}
	return decodeVectorBytes(raw)
}

// base64VectorScratch reuses the raw decoded bytes and canonical base64 buffer
// across records in one ingest stream, so validation does not allocate a new
// vector for every miss.
type base64VectorScratch struct {
	raw       []byte
	canonical []byte
}

// decodeCanonical decodes an embedding, validates dimensions and finiteness,
// and returns the decoded vector when wantVec is true plus the canonical base64
// encoding of the raw little-endian bytes (no CR/LF and no non-zero trailing
// pad bits) and the SHA-256 fingerprint of those raw bytes. Raw-byte
// fingerprinting makes duplicate detection independent of the wire base64 form.
// The returned canonical slice is only valid until the next decodeCanonical.
func (s *base64VectorScratch) decodeCanonical(b64 string, wantVec bool) (vec []float32, canonicalB64 []byte, fingerprint [sha256.Size]byte, err error) {
	raw, err := base64.StdEncoding.AppendDecode(s.raw[:0], []byte(b64))
	if err != nil {
		return nil, nil, fingerprint, fmt.Errorf("invalid base64 embedding: %w", err)
	}
	s.raw = raw
	if wantVec {
		vec, err = decodeVectorBytes(raw)
		if err != nil {
			return nil, nil, fingerprint, err
		}
	} else if err := validateVectorBytes(raw); err != nil {
		return nil, nil, fingerprint, err
	}
	canonicalB64 = base64.StdEncoding.AppendEncode(s.canonical[:0], raw)
	s.canonical = canonicalB64
	fingerprint = sha256.Sum256(raw)
	return vec, canonicalB64, fingerprint, nil
}

func validateVectorBytes(raw []byte) error {
	if len(raw) != CanonicalDim*4 {
		return fmt.Errorf("unexpected embedding byte length %d, want %d", len(raw), CanonicalDim*4)
	}
	for i := range CanonicalDim {
		bits := binary.LittleEndian.Uint32(raw[i*4 : i*4+4])
		if bits&float32ExpMask == float32ExpMask {
			return fmt.Errorf("non-finite float32 at index %d", i)
		}
	}
	return nil
}

func decodeVectorBytes(raw []byte) ([]float32, error) {
	if err := validateVectorBytes(raw); err != nil {
		return nil, err
	}
	vec := make([]float32, CanonicalDim)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4 : i*4+4]))
	}
	return vec, nil
}

// CosineSimilarity computes cosine similarity between two equal-length vectors.
func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		av := float64(a[i])
		bv := float64(b[i])
		dot += av * bv
		normA += av * av
		normB += bv * bv
	}
	denom := math.Sqrt(normA) * math.Sqrt(normB)
	if denom == 0 {
		return 0
	}
	return dot / denom
}

// L2Distance computes Euclidean distance between two equal-length vectors.
func L2Distance(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return math.Inf(1)
	}
	var sum float64
	for i := range a {
		d := float64(a[i]) - float64(b[i])
		sum += d * d
	}
	return math.Sqrt(sum)
}

// VerifyParity checks that every golden canary vector produced by an external
// GPU worker matches the local reference within (minCosine, maxL2Diff).
func VerifyParity(reference, candidate map[string][]float32, minCosine, maxL2Diff float64) (ParityReport, error) {
	if len(reference) == 0 {
		return ParityReport{}, fmt.Errorf("empty parity reference")
	}
	report := ParityReport{
		MinCosine: 1.0,
		MaxL2Diff: 0.0,
	}
	for digest, refVec := range reference {
		candVec, ok := candidate[digest]
		if !ok {
			report.Passed = false
			report.FailureReason = fmt.Sprintf("missing canary digest %s", digest[:min(len(digest), 12)])
			return report, fmt.Errorf("%w: %s", ErrParityMismatch, report.FailureReason)
		}
		if len(candVec) != len(refVec) {
			report.Passed = false
			report.FailureReason = fmt.Sprintf("canary %s dim=%d, want %d", digest[:min(len(digest), 12)], len(candVec), len(refVec))
			return report, fmt.Errorf("%w: %s", ErrParityMismatch, report.FailureReason)
		}
		cos := CosineSimilarity(refVec, candVec)
		l2 := L2Distance(refVec, candVec)
		if cos < report.MinCosine {
			report.MinCosine = cos
		}
		if l2 > report.MaxL2Diff {
			report.MaxL2Diff = l2
		}
		report.Checked++
	}
	if report.MinCosine < minCosine || report.MaxL2Diff > maxL2Diff {
		report.Passed = false
		report.FailureReason = fmt.Sprintf(
			"min_cosine=%.6f (< %.6f) or max_l2_diff=%.6f (> %.6f)",
			report.MinCosine, minCosine, report.MaxL2Diff, maxL2Diff,
		)
		return report, fmt.Errorf("%w: %s", ErrParityMismatch, report.FailureReason)
	}
	report.Passed = true
	return report, nil
}
