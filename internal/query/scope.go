package query

import (
	"strings"
	"unicode"
)

// Scope é o que a sintaxe websearch de q (aspas para frase exata, `-` para
// exclusão, `or` para alternativas) exige das listas semânticas da busca
// híbrida. O FTS lê a sintaxe inteira (websearch_to_tsquery); as listas
// semânticas não têm condição de texto, então sem isto um item excluído volta
// por elas (DEV-1170).
type Scope struct {
	// Text é o texto que vira embedding e HyDE: q sem os termos e as frases
	// excluídos e sem as aspas. Vazio quando q só tem exclusões.
	Text string

	// Restriction é a sintaxe websearch que as listas semânticas aplicam por cima
	// do filtro de elegibilidade: só as partes negativas e de frase de q, com os
	// termos soltos relaxados, porque as listas existem para recuperar itens que
	// não trazem o termo. Vazia = nada a restringir.
	Restriction string

	// Supported é falso quando q usa sintaxe que o Go não lê com a certeza de
	// que o Postgres a leria igual (`-` solto, aspas sem fechar, pontuação
	// exótica numa palavra). Quem chama usa a busca só FTS, que o Postgres
	// interpreta sozinho, em vez de arriscar uma restrição diferente da do FTS.
	Supported bool
}

type termKind int

const (
	termWord           termKind = iota // termo solto
	termExcluded                       // -termo
	termPhrase                         // "frase"
	termExcludedPhrase                 // -"frase"
	termOr                             // or
)

// term é um operando ou operador de q. raw é o texto de q como o Postgres o lê
// e words, o que sobra dele sem operadores nem aspas.
type term struct {
	kind  termKind
	raw   string
	words string
}

// ParseScope lê a sintaxe websearch de searchQuery e devolve o que as listas
// semânticas precisam dela.
//
// Sem aspas e sem `-` que possa ser exclusão, nada restringe as listas (um `or`
// não restringe): o texto segue sendo o de q, inalterado. Com aspas ou exclusão, q
// precisa estar no subconjunto bem formado que o parser abaixo reconhece; fora
// dele, Supported é falso.
//
// A restrição respeita a precedência do Postgres (o `or` separa grupos de termos
// ligados por E): cada grupo contribui com as suas exclusões e frases, e um
// grupo só de termos soltos não restringe nada, então a restrição inteira some,
// como no FTS, em que esse grupo casaria qualquer item que tenha o termo.
func ParseScope(searchQuery string) Scope {
	if !hasQuoteOrExclusion(searchQuery) {
		return Scope{Text: searchQuery, Supported: true}
	}

	terms, ok := lexWebsearch(strings.Join(strings.Fields(searchQuery), " "))
	if !ok {
		return Scope{}
	}

	var words, groups, leaves []string // leaves: exclusões e frases do grupo corrente
	restricts := true
	closeGroup := func() {
		if len(leaves) == 0 {
			restricts = false // grupo só de termos soltos: não restringe
		} else {
			groups = append(groups, strings.Join(leaves, " "))
		}
		leaves = nil
	}
	for _, t := range terms {
		switch t.kind {
		case termOr:
			closeGroup()
		case termWord:
			words = append(words, t.words)
		case termPhrase:
			words = append(words, t.words)
			leaves = append(leaves, t.raw)
		case termExcluded, termExcludedPhrase:
			leaves = append(leaves, t.raw)
		}
	}
	closeGroup()

	scope := Scope{Text: strings.Join(words, " "), Supported: true}
	if restricts {
		scope.Restriction = strings.Join(groups, " or ")
	}
	return scope
}

// hasQuoteOrExclusion diz se q tem aspas ou um `-` que o Postgres pode ler como
// exclusão: o hífen no meio de uma palavra (`habite-se`, `e-mail`) é parte dela,
// mas um `-` no começo, no fim ou ao lado de qualquer outra coisa (um espaço,
// pontuação como em `a|-b`) pode ser o operador.
func hasQuoteOrExclusion(searchQuery string) bool {
	if strings.Contains(searchQuery, `"`) {
		return true
	}
	characters := []rune(searchQuery)
	isWordCharacter := func(character rune) bool {
		return unicode.IsLetter(character) || unicode.IsDigit(character) || unicode.IsMark(character)
	}
	for i, character := range characters {
		if character != '-' {
			continue
		}
		if i == 0 || i == len(characters)-1 || !isWordCharacter(characters[i-1]) || !isWordCharacter(characters[i+1]) {
			return true
		}
	}
	return false
}

// lexWebsearch separa q (com espaços já normalizados) em termos. Devolve false
// diante de qualquer coisa fora do subconjunto bem formado:
//   - `-` sem termo colado, `--termo` ou `-` no fim;
//   - aspas sem fechar, vazias, ou seguidas de texto colado;
//   - aspas no meio de uma palavra;
//   - palavra com pontuação que o Postgres trata como operador ou delimitador;
//   - `or` no começo, no fim ou depois de outro `or` (o Postgres o lê então como
//     palavra, não como operador).
func lexWebsearch(searchQuery string) ([]term, bool) {
	var terms []term
	for pos := 0; pos < len(searchQuery); {
		if searchQuery[pos] == ' ' {
			pos++
			continue
		}
		start := pos
		excluded := searchQuery[pos] == '-'
		if excluded {
			pos++
		}
		if pos >= len(searchQuery) {
			return nil, false
		}

		if searchQuery[pos] == '"' {
			closing := strings.IndexByte(searchQuery[pos+1:], '"')
			if closing < 0 {
				return nil, false
			}
			phrase := searchQuery[pos+1 : pos+1+closing]
			pos += closing + 2
			if strings.TrimSpace(phrase) == "" || (pos < len(searchQuery) && searchQuery[pos] != ' ') {
				return nil, false
			}
			kind := termPhrase
			if excluded {
				kind = termExcludedPhrase
			}
			terms = append(terms, term{kind: kind, raw: searchQuery[start:pos], words: phrase})
			continue
		}

		wordStart := pos
		for pos < len(searchQuery) && searchQuery[pos] != ' ' {
			pos++
		}
		word := searchQuery[wordStart:pos]
		if !isPlainWord(word) {
			return nil, false
		}
		switch {
		case excluded:
			terms = append(terms, term{kind: termExcluded, raw: searchQuery[start:pos]})
		case strings.EqualFold(word, "or"):
			if len(terms) == 0 || terms[len(terms)-1].kind == termOr || strings.TrimSpace(searchQuery[pos:]) == "" {
				return nil, false
			}
			terms = append(terms, term{kind: termOr, raw: word})
		default:
			terms = append(terms, term{kind: termWord, raw: word, words: word})
		}
	}
	return terms, len(terms) > 0
}

// isPlainWord diz se word é uma palavra que o Postgres lê como um único
// operando: letras, dígitos e marcas, mais `_ . / @ + , ; ? %` e `-` no meio
// (como em `habite-se`). Um `-` no começo seria um segundo operador (`--termo`).
// Os caracteres de operador do tsquery (`! & | ( ) < :`), as aspas simples e a
// barra invertida ficam de fora: esses caracteres repartem a palavra em
// operandos, e uma palavra solta como `a|-b` esconderia uma exclusão da
// restrição.
func isPlainWord(word string) bool {
	if word == "" || word[0] == '-' {
		return false
	}
	for _, character := range word {
		if unicode.IsLetter(character) || unicode.IsDigit(character) || unicode.IsMark(character) {
			continue
		}
		if !strings.ContainsRune("-_./@+,;?%", character) {
			return false
		}
	}
	return true
}
