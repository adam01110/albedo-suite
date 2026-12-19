//// Import receipts and transfer digests are bytes earlier daemons wrote, so
//// the Gleam codec must produce and accept exactly the native term format.
//// The golden values came from the former Erlang codec.
////
//// The filesystem tests check workspace slug collision prevention, that a
//// spelling through a symbolic link never shares another directory's memory,
//// additive fallback to legacy unhashed directories and their adoption by the
//// first write, legacy locks shared by every spelling of one directory,
//// non-ASCII $ALBEDO_HOME paths, read-path recovery of pending `.imports`
//// receipts, and bounded staged transfer reads against real directories.

import albedo_bytes/ids
import albedo_bytes/term_codec
import albedo_env
import albedo_ext_memory/extension
import albedo_ext_memory/files
import albedo_file
import albedo_file/info as file_info
import albedo_property
import albedo_protect
import albedo_sdk/extension as sdk_extension
import albedo_sdk/transfer
import gleam/bit_array
import gleam/dynamic
import gleam/erlang/atom
import gleam/erlang/process
import gleam/list
import gleam/option.{None, Some}
import gleam/result
import gleam/string
import qcheck

pub fn receipts_keep_their_stored_bytes_test() -> Nil {
  assert bit_array.base16_encode(
      files.encode_receipt(files.Done([#(<<"k">>, <<"d">>)])),
    )
    == "836802610168027704646F6E656C0000000168026D000000016B6D00000001646A"
  assert bit_array.base16_encode(
      files.encode_receipt(files.Pending([], <<"b">>, <<"a">>)),
    )
    == "83680261016804770770656E64696E676A6D00000001626D0000000161"
  assert bit_array.base16_encode(files.term_digest(#("origin", "transfer")))
    == "CF415F5B255D856BBCB7A67B161444A3FE3723D704567C8F918B9CEC2A9A60F7"
}

pub fn stored_receipts_decode_to_their_state_test() -> Nil {
  let assert Ok(done) =
    bit_array.base16_decode(
      "836802610168027704646F6E656C0000000168026D000000016B6D00000001646A",
    )
  assert files.decode_receipt(done) == Ok(files.Done([#(<<"k">>, <<"d">>)]))
  let assert Ok(pending) =
    bit_array.base16_decode(
      "83680261016804770770656E64696E676A6D00000001626D0000000161",
    )
  assert files.decode_receipt(pending)
    == Ok(files.Pending([], <<"b">>, <<"a">>))
}

pub fn malformed_receipts_are_refused_test() -> Nil {
  assert files.decode_receipt(<<"garbage">>)
    == Error("invalid memory import receipt")
  // {2, {done, []}}: an unknown version.
  let assert Ok(version) =
    bit_array.base16_decode("836802610268027704646F6E656A")
  assert files.decode_receipt(version) == Error("invalid memory import receipt")
  // {1, {done, [x]}}: a source that is not a pair of binaries.
  let assert Ok(source) =
    bit_array.base16_decode("836802610168027704646F6E656C000000017701786A")
  assert files.decode_receipt(source) == Error("invalid memory import sources")
}

pub fn slug_prevents_collisions_and_bounds_length_property_test() -> Nil {
  let prefix_gen =
    qcheck.from_generators(qcheck.return("/ws/"), [
      qcheck.return("/café-λ/"),
      qcheck.return("box:/srv/"),
      qcheck.return(""),
      qcheck.return("/" <> string.repeat("segment-", 25)),
    ])
  let stem_gen =
    qcheck.from_generators(qcheck.return("a"), [
      qcheck.return("café"),
      qcheck.return("日本語"),
    ])
  let sep_gen =
    qcheck.from_generators(qcheck.return("-"), [
      qcheck.return("_"),
      qcheck.return("/"),
      qcheck.return("."),
      qcheck.return(" "),
      qcheck.return(":"),
      qcheck.return("é"),
      qcheck.return("λ"),
    ])
  let pair_gen =
    qcheck.tuple4(prefix_gen, stem_gen, sep_gen, sep_gen)
    |> qcheck.map(fn(parts) {
      let #(prefix, stem, sep1, sep2) = parts
      let alt = case sep1 == sep2 {
        True if sep1 == "-" -> "_"
        True -> "-"
        False -> sep2
      }
      #(prefix <> stem <> sep1 <> "b", prefix <> stem <> alt <> "b")
    })

  albedo_property.run(100, pair_gen, fn(pair) {
    let #(w1, w2) = pair
    assert w1 != w2
    let s1 = files.slug(w1)
    let s2 = files.slug(w2)
    assert s1 != s2
    assert string.code_unit_size(s1) <= 255
    assert string.code_unit_size(s2) <= 255
  })

  // Spellings are hashed verbatim, as the daemon keys workspaces, and
  // boundary forms stay bounded.
  assert files.slug("/ws/a/../b") != files.slug("/ws/b")
  assert files.slug("/ws/b/") != files.slug("/ws/b")
  assert files.slug("box:/srv/app") != files.slug("/srv/app")
  assert string.starts_with(files.slug(""), "workspace-")
  assert string.code_unit_size(files.slug("")) <= 255
  assert files.slug("/ws/a-b") != files.slug("/ws/a_b")
  assert files.slug("/ws/a-b") != files.slug("/ws/a/b")
  assert files.slug("/ws/a_b") != files.slug("/ws/a/b")
}

/// `/ws/link/../project` names `/elsewhere/project` when `link` points at
/// `/elsewhere/sub`, so it must not share `/ws/project`'s memory, whichever is
/// written first. The workspaces live in a real directory tree to make the
/// link real, though memory never resolves them.
pub fn a_path_through_a_link_keeps_its_own_memory_property_test() -> Nil {
  use linked_first <- albedo_property.run(4, qcheck.bool())
  use home <- with_home("albedo-mem-link")
  let tree = albedo_file.join(home, "tree")
  let assert Ok(Nil) = albedo_file.ensure_directory(tree <> "/ws/project")
  let assert Ok(Nil) = albedo_file.ensure_directory(tree <> "/elsewhere/sub")
  let assert Ok(Nil) =
    albedo_file.ensure_directory(tree <> "/elsewhere/project")
  assert make_symlink(tree <> "/elsewhere/sub", tree <> "/ws/link") == ok()
  let direct = tree <> "/ws/project"
  let through = tree <> "/ws/link/../project"
  let #(first, second) = case linked_first {
    True -> #(through, direct)
    False -> #(direct, through)
  }
  let assert Ok(_) = files.save(first, "first")
  let assert Ok(_) = files.save(second, "second")
  assert files.read(first) == Ok("first")
  assert files.read(second) == Ok("second")
}

pub fn colliding_workspaces_isolate_storage_property_test() -> Nil {
  let pair_gen =
    qcheck.from_generators(qcheck.return(#("/ws/a-b", "/ws/a_b")), [
      qcheck.return(#("/ws/a-b", "/ws/a/b")),
      qcheck.return(#("/ws/café-λ", "/ws/café_λ")),
      qcheck.return(#("box:/srv/a-b", "box:/srv/a_b")),
      qcheck.return(#(
        "/ws/" <> string.repeat("x", 200) <> "-one",
        "/ws/" <> string.repeat("x", 200) <> "-two",
      )),
    ])

  albedo_property.run(12, pair_gen, fn(pair) {
    let #(w1, w2) = pair
    use _home <- with_home("albedo-mem-isolate")
    let assert Ok(_) = files.save(w1, "mem-1")
    let assert Ok(_) = files.journal(w1, "2026-01-01", "day-1")
    let assert Ok(_) = files.save(w2, "mem-2")
    let assert Ok(_) = files.journal(w2, "2026-01-01", "day-2")
    assert files.read(w1) == Ok("mem-1")
    assert files.read(w2) == Ok("mem-2")
    assert files.documents([w1])
      == Ok(#(
        [
          #(w1, "memory.md", "mem-1"),
          #(w1, "journal/2026-01-01.md", "day-1\n"),
        ],
        False,
      ))
    assert files.documents([w2])
      == Ok(#(
        [
          #(w2, "memory.md", "mem-2"),
          #(w2, "journal/2026-01-01.md", "day-2\n"),
        ],
        False,
      ))
  })
}

pub fn legacy_fallback_and_non_ascii_home_test() -> Nil {
  use home <- with_home("albedo-mem-café-λ")

  // Reading or listing a missing workspace does not create empty directories.
  let absent = "/ws/never-written-café"
  assert files.read(absent) == Ok("")
  assert files.load([absent]) == Ok("")
  assert files.documents([absent]) == Ok(#([], False))
  assert file_info.read(files.directory(absent)) == Error(file_info.Missing)

  // Direct journal and documents operations work under a non-ASCII ALBEDO_HOME.
  let w_utf8 = "/ws/café-λ-project"
  let assert Ok(_) = files.journal(w_utf8, "2026-02-03", "journal under café-λ")
  assert files.documents([w_utf8])
    == Ok(#(
      [#(w_utf8, "journal/2026-02-03.md", "journal under café-λ\n")],
      False,
    ))
  assert files.export_snapshot(w_utf8)
    == Ok(
      files.Snapshot(w_utf8, [
        #("journal/2026-02-03.md", "journal under café-λ\n"),
      ]),
    )

  // A legacy directory under the non-ASCII home is read, then adopted.
  let w_legacy = "/ws/café-λ-legacy"
  let legacy =
    albedo_file.join_all([home, "memories", "-ws-caf----legacy", "memory.md"])
  let assert Ok(Nil) = albedo_file.make_parent(legacy)
  let assert Ok(Nil) = albedo_file.write(legacy, <<"legacy café-λ":utf8>>)
  assert files.read(w_legacy) == Ok("legacy café-λ")
  assert file_info.read(files.directory(w_legacy)) == Error(file_info.Missing)
  let assert Ok(_) = files.append(w_legacy, "λ note")
  assert files.read(w_legacy) == Ok("legacy café-λ\nλ note\n")
  let assert Ok(_) = file_info.read(files.directory(w_legacy))
  assert albedo_file.read(legacy) == Ok(<<"legacy café-λ":utf8>>)
}

/// The first write after an upgrade: what a legacy unhashed directory holds,
/// and the one write that creates the hashed directory.
type Legacy {
  Legacy(memory: String, days: List(String), write: Write)
}

type Write {
  Save(text: String)
  Append(note: String)
  Journal(day: String, note: String)
}

fn legacy_generator() -> qcheck.Generator(Legacy) {
  let day =
    qcheck.from_generators(qcheck.return("2026-01-01"), [
      qcheck.return("2026-01-02"),
      qcheck.return("2026-01-03"),
    ])
  let memory =
    qcheck.from_generators(qcheck.return(""), [qcheck.return("legacy café\n")])
  let days =
    qcheck.from_generators(qcheck.return([]), [
      qcheck.return(["2026-01-01"]),
      qcheck.return(["2026-01-01", "2026-01-02"]),
    ])
  let write =
    qcheck.from_generators(qcheck.return(Save("saved λ")), [
      qcheck.return(Append("appended")),
      qcheck.map(day, fn(day) { Journal(day, "noted") }),
    ])
  use #(memory, days, write) <- qcheck.map(qcheck.tuple3(memory, days, write))
  Legacy(memory, days, write)
}

/// The text a note adds to a file holding `before`.
fn appended(before: String, note: String) -> String {
  case before {
    "" -> before <> note <> "\n"
    _ -> before <> "\n" <> note <> "\n"
  }
}

/// Whatever the legacy directory holds and whichever write comes first, every
/// legacy file stays readable afterwards next to the write, and the legacy
/// directory is left as it was for an older daemon.
pub fn first_write_keeps_every_legacy_file_property_test() -> Nil {
  use sample <- albedo_property.run(40, legacy_generator())
  use home <- with_home("albedo-mem-legacy")
  let workspace = "/ws/legacy_one"
  let legacy = albedo_file.join_all([home, "memories", "-ws-legacy-one"])

  let assert Ok(Nil) =
    albedo_file.ensure_directory(albedo_file.join(legacy, "journal"))
  case sample.memory {
    "" -> Nil
    text -> {
      let assert Ok(Nil) =
        albedo_file.write(albedo_file.join(legacy, "memory.md"), <<text:utf8>>)
      Nil
    }
  }
  list.each(sample.days, fn(day) {
    let assert Ok(Nil) =
      albedo_file.write(legacy_journal(legacy, day), <<
        "legacy ":utf8,
        day:utf8,
      >>)
  })
  // Before any write, reads see the legacy directory and create nothing.
  let legacy_days =
    list.map(sample.days, fn(day) {
      #("journal/" <> day <> ".md", "legacy " <> day)
    })
  let before = case sample.memory {
    "" -> legacy_days
    text -> [#("memory.md", text), ..legacy_days]
  }
  assert files.documents([workspace])
    == Ok(#(list.map(before, fn(file) { #(workspace, file.0, file.1) }), False))
  assert file_info.read(files.directory(workspace)) == Error(file_info.Missing)

  let expected = apply_legacy_write(sample, workspace, legacy_days)
  let assert Ok(_) = file_info.read(files.directory(workspace))
  assert files.documents([workspace])
    == Ok(#(
      list.map(expected, fn(file) { #(workspace, file.0, file.1) }),
      False,
    ))
  list.each(sample.days, fn(day) {
    assert albedo_file.read(legacy_journal(legacy, day))
      == Ok(<<"legacy ":utf8, day:utf8>>)
  })
  case sample.memory {
    "" -> Nil
    text -> {
      assert albedo_file.read(albedo_file.join(legacy, "memory.md"))
        == Ok(<<text:utf8>>)
    }
  }
}

fn apply_legacy_write(
  sample: Legacy,
  workspace: String,
  legacy_days: List(#(String, String)),
) -> List(#(String, String)) {
  case sample.write {
    Save(text) -> {
      let assert Ok(_) = files.save(workspace, text)
      [#("memory.md", text), ..legacy_days]
    }
    Append(note) -> {
      let assert Ok(_) = files.append(workspace, note)
      [#("memory.md", appended(sample.memory, note)), ..legacy_days]
    }
    Journal(day, note) -> {
      let assert Ok(_) = files.journal(workspace, day, note)
      let relative = "journal/" <> day <> ".md"
      let previous = list.key_find(legacy_days, relative) |> result.unwrap("")
      let days =
        list.key_set(legacy_days, relative, appended(previous, note))
        |> list.sort(fn(a, b) { string.compare(a.0, b.0) })
      case sample.memory {
        "" -> days
        text -> [#("memory.md", text), ..days]
      }
    }
  }
}

fn legacy_journal(dir: String, day: String) -> String {
  albedo_file.join_all([dir, "journal", day <> ".md"])
}

/// What a legacy receipt holds when the first write adopts its directory.
type LegacyReceipt {
  Decodable
  PastTheBound
  Undecodable
}

/// Adoption reads each legacy receipt within its bound and decodes it before
/// copying it. A receipt it cannot accept, on `memory.md` or on a journal file
/// the write does not touch, refuses the adoption and the write: no hashed
/// directory appears, and the legacy directory keeps every byte.
pub fn adoption_refuses_a_legacy_receipt_it_cannot_read_test() -> Nil {
  use kind <- list.each([Decodable, PastTheBound, Undecodable])
  use file <- list.each(["memory.md", "journal/2026-01-01.md"])
  use home <- with_home("albedo-mem-legacy-receipt")
  let workspace = "/ws/legacy_receipt"
  let legacy = albedo_file.join_all([home, "memories", "-ws-legacy-receipt"])
  let path = albedo_file.join(legacy, file)
  let bytes = case kind {
    Decodable -> files.encode_receipt(files.Done([#(<<"k">>, <<"d">>)]))
    // A well-formed receipt past the bound, so only the size check
    // refuses it.
    PastTheBound ->
      files.encode_receipt(
        files.Done(list.repeat(#(<<0:size(256)>>, <<0:size(256)>>), 45_000)),
      )
    Undecodable -> <<"not a receipt">>
  }
  let assert Ok(Nil) = albedo_file.make_parent(path)
  let assert Ok(Nil) = albedo_file.write(path, <<"legacy":utf8>>)
  let assert Ok(Nil) = albedo_file.write(path <> ".imports", bytes)
  let written = files.save(workspace, "saved")
  let adopted = file_info.read(files.directory(workspace))
  case kind {
    Decodable -> {
      let assert Ok(_) = written
      let assert Ok(_) = adopted
      assert albedo_file.read(albedo_file.join(
          files.directory(workspace),
          file <> ".imports",
        ))
        == Ok(bytes)
    }
    PastTheBound -> {
      let receipt = path <> ".imports"
      let assert Ok(found) = file_info.read(receipt)
      let assert Error(too_large) = files.receipt_bytes(receipt, found.size)
      assert written == Error(too_large)
      assert adopted == Error(file_info.Missing)
    }
    Undecodable -> {
      let assert Error(_) = written
      assert adopted == Error(file_info.Missing)
    }
  }
  assert albedo_file.read(path) == Ok(<<"legacy":utf8>>)
  assert albedo_file.read(path <> ".imports") == Ok(bytes)
}

type Reader {
  ReadMemory
  LoadOwn
  LoadLinked
  ReadDocuments
}

pub fn read_paths_recover_pending_imports_property_test() -> Nil {
  let initial_gen =
    qcheck.from_generators(qcheck.return(""), [qcheck.return("existing-café")])
  let imported_gen =
    qcheck.from_generators(qcheck.return("imported-λ"), [
      qcheck.return("imported\nmultiline"),
    ])
  let reader_gen =
    qcheck.from_generators(qcheck.return(ReadMemory), [
      qcheck.return(LoadOwn),
      qcheck.return(LoadLinked),
      qcheck.return(ReadDocuments),
    ])
  let case_gen = qcheck.tuple3(initial_gen, imported_gen, reader_gen)

  albedo_property.run(20, case_gen, fn(sample) {
    let #(initial, imported, reader) = sample
    // albedo-suite: the index lists the paragraph's first line.
    let assert [topic, ..] = string.split(imported, "\n")
    use _home <- with_home("albedo-mem-recover")
    let w = "/ws/recover"
    let root = files.directory(w)
    let mem_path = albedo_file.join(root, "memory.md")
    let journal_dir = albedo_file.join(root, "journal")
    let assert Ok(Nil) = albedo_file.ensure_directory(journal_dir)
    case initial {
      "" -> Nil
      _ -> {
        let assert Ok(_) = files.save(w, initial)
        Nil
      }
    }
    let receipt =
      files.encode_receipt(
        files.Pending([#(<<"k1">>, <<"d1">>)], <<initial:utf8>>, <<
          imported:utf8,
        >>),
      )
    let assert Ok(Nil) = albedo_file.write(mem_path <> ".imports", receipt)
    let journal_path = albedo_file.join(journal_dir, "2026-03-04.md")
    let journal_receipt =
      files.encode_receipt(
        files.Pending([#(<<"k2">>, <<"d2">>)], <<>>, <<imported:utf8>>),
      )
    let assert Ok(Nil) =
      albedo_file.write(journal_path <> ".imports", journal_receipt)

    case reader {
      ReadMemory -> {
        assert files.read(w) == Ok(imported)
      }
      // albedo-suite: load and linked return the topic index (the first line
      // of each paragraph under a heading naming its workspace), not the raw
      // text; the recovered text itself is asserted below.
      LoadOwn -> {
        let assert Ok(loaded) = files.load([w])
        assert string.contains(loaded, "\n## " <> w <> "\n- " <> topic <> "\n")
      }
      LoadLinked -> {
        let assert Ok(loaded) = files.load(["/ws/empty-own", w])
        assert string.contains(loaded, "\n## " <> w <> "\n- " <> topic <> "\n")
        assert string.contains(
          files.linked([w]),
          "\n## " <> w <> "\n- " <> topic <> "\n",
        )
      }
      ReadDocuments -> {
        assert files.documents([w])
          == Ok(#(
            [
              #(w, "memory.md", imported),
              #(w, "journal/2026-03-04.md", imported),
            ],
            False,
          ))
      }
    }

    assert albedo_file.read(mem_path) == Ok(<<imported:utf8>>)
    let assert Ok(committed_bytes) = albedo_file.read(mem_path <> ".imports")
    assert files.decode_receipt(committed_bytes)
      == Ok(files.Done([#(<<"k1">>, <<"d1">>)]))
    case reader {
      ReadDocuments -> {
        assert albedo_file.read(journal_path) == Ok(<<imported:utf8>>)
        let assert Ok(j_bytes) = albedo_file.read(journal_path <> ".imports")
        assert files.decode_receipt(j_bytes)
          == Ok(files.Done([#(<<"k2">>, <<"d2">>)]))
      }
      _ -> Nil
    }
  })
}

/// Regression: the hashed directory of `/ws/alpha` was also the legacy
/// directory of the workspace named `/ws/alpha-<that hash>`, so `/ws/alpha`
/// read the other's legacy memory and its first write landed among those
/// legacy files.
pub fn a_hashed_directory_is_never_another_workspaces_legacy_one_test() -> Nil {
  use home <- with_home("albedo-mem-v2")
  let alpha = "/ws/alpha"
  let slug = files.slug(alpha)
  let hash = string.drop_start(slug, string.length(slug) - 16)
  let twin = "/ws/alpha-" <> hash
  let twin_legacy =
    albedo_file.join_all([home, "memories", "-ws-alpha-" <> hash, "memory.md"])
  let assert Ok(Nil) = albedo_file.make_parent(twin_legacy)
  let assert Ok(Nil) = albedo_file.write(twin_legacy, <<"twin legacy">>)

  assert files.read(alpha) == Ok("")
  let assert Ok(_) = files.save(alpha, "alpha")
  assert files.read(alpha) == Ok("alpha")
  assert files.read(twin) == Ok("twin legacy")
  assert albedo_file.read(twin_legacy) == Ok(<<"twin legacy">>)
}

type Sibling {
  /// A read that falls back to the shared legacy directory.
  FallbackRead
  /// The first write, which adopts the shared legacy directory.
  AdoptingWrite
}

/// `/ws/a-b` and `/ws/a_b` share the legacy directory `-ws-a-b` but not a
/// workspace lock, and so does `/ws/alias`, whose legacy directory is a
/// link to it: a second spelling of one directory, as `Foo_Bar` and
/// `foo-bar` are on a case-insensitive file system. While `/ws/a-b` finishes
/// a pending import there, holding that directory's lock, a fallback read or
/// adopting first write of the sibling must wait for it; otherwise an
/// adoption can copy `memory.md` before the import and its receipt after,
/// losing the imported text for good.
pub fn workspaces_sharing_a_legacy_directory_wait_for_its_lock_test() -> Nil {
  use sibling <- list.each([FallbackRead, AdoptingWrite])
  use workspace <- list.each(["/ws/a_b", "/ws/alias"])
  use home <- with_home("albedo-mem-shared-legacy")
  let legacy = albedo_file.join_all([home, "memories", "-ws-a-b"])
  let memory = albedo_file.join(legacy, "memory.md")
  let sources = [#(<<"k">>, <<"d">>)]
  let assert Ok(Nil) = albedo_file.ensure_directory(legacy)
  assert make_symlink(
      legacy,
      albedo_file.join_all([home, "memories", "-ws-alias"]),
    )
    == ok()
  let assert Ok(Nil) = albedo_file.write(memory, <<"old">>)
  let assert Ok(Nil) =
    albedo_file.write(
      memory <> ".imports",
      files.encode_receipt(
        files.Pending(sources, <<"old">>, <<"old imported">>),
      ),
    )
  let done = process.new_subject()
  let assert Ok(Nil) =
    files.holding_legacy(legacy, fn() {
      process.spawn(fn() {
        process.send(done, case sibling {
          FallbackRead -> files.read(workspace)
          AdoptingWrite -> files.append(workspace, "note")
        })
      })
      // The sibling's import finishes while the lock is held.
      assert process.receive(done, 150) == Error(Nil)
      let assert Ok(Nil) = albedo_file.write(memory, <<"old imported">>)
      albedo_file.write(
        memory <> ".imports",
        files.encode_receipt(files.Done(sources)),
      )
      |> result.map_error(fn(error) { albedo_file.describe(error.reason) })
    })
  let assert Ok(Ok(_)) = process.receive(done, 10_000)
  let expected = case sibling {
    FallbackRead -> "old imported"
    AdoptingWrite -> "old imported\nnote\n"
  }
  assert files.read(workspace) == Ok(expected)
}

/// How a receipt is stored: its pending payload sizes and whether the term is
/// compressed, which the writer never does.
type StoredReceipt {
  StoredReceipt(before: Int, after: Int, compressed: Bool)
}

/// A pending receipt decodes only when it is uncompressed and both payloads
/// fit the 1 MiB file limit; a compressed term could expand far past the
/// bytes read, and an oversized payload could never be applied.
pub fn receipts_refuse_compression_and_oversized_payloads_property_test() -> Nil {
  let size =
    qcheck.from_generators(qcheck.return(65_536), [
      qcheck.return(1_048_576),
      qcheck.return(1_048_577),
    ])
  let stored_gen =
    qcheck.map3(size, size, qcheck.bool(), fn(before, after, compressed) {
      StoredReceipt(before, after, compressed)
    })
  use stored <- albedo_property.run(20, stored_gen)
  let receipt =
    files.Pending(
      [#(<<"k">>, <<"d">>)],
      <<string.repeat("b", stored.before):utf8>>,
      <<string.repeat("a", stored.after):utf8>>,
    )
  let bytes = case stored.compressed {
    True -> term_codec.encode_compressed(#(1, receipt), 6)
    False -> files.encode_receipt(receipt)
  }
  let fits =
    !stored.compressed
    && stored.before <= 1_048_576
    && stored.after <= 1_048_576
  assert result.is_ok(files.decode_receipt(bytes)) == fits
}

/// A receipt file larger than any the writer produces is refused rather than
/// read whole, even when its term is well formed.
/// A receipt past 3 MiB is refused without being read whole. A sparse
/// receipt of 1 TiB, which reading whole cannot finish or allocate, gets the
/// refusal a receipt one byte past the bound gets, both through a read and
/// when it has grown since its size was read.
pub fn a_receipt_past_the_size_bound_is_refused_test() -> Nil {
  use _home <- with_home("albedo-mem-big-receipt")
  let just_over = "/ws/just-over"
  let huge = "/ws/huge"
  let assert Ok(_) = files.save(just_over, "kept")
  let assert Ok(_) = files.save(huge, "kept")
  let receipt = fn(w) {
    albedo_file.join(files.directory(w), "memory.md.imports")
  }
  let assert Ok(Nil) =
    albedo_file.write(receipt(just_over), <<0:size(8 * 3_145_729)>>)
  let assert Ok(file) = open(receipt(huge), [Write, Raw])
  assert pwrite(file, 1_099_511_627_776, <<1>>) == ok()
  assert close(file) == ok()
  let refused = files.read(just_over)
  let assert Error(_) = refused
  assert files.read(huge) == refused
  assert result.replace(files.receipt_bytes(receipt(huge), 0), "read")
    == result.replace(refused, "read")
}

type Unrecoverable {
  CorruptReceipt
  EditedDuringImport
}

/// An import that cannot be recovered fails `documents`, which grep and
/// search answer from, instead of leaving the file out and reporting no
/// matches. The file and its receipt stay as they were.
pub fn documents_reports_an_import_it_cannot_recover_property_test() -> Nil {
  let case_gen =
    qcheck.tuple3(
      qcheck.from_generators(qcheck.return("memory.md"), [
        qcheck.return("journal/2026-03-05.md"),
      ]),
      qcheck.from_generators(qcheck.return(CorruptReceipt), [
        qcheck.return(EditedDuringImport),
      ]),
      qcheck.bool(),
    )
  use #(relative, failure, linked) <- albedo_property.run(16, case_gen)
  use _home <- with_home("albedo-mem-unrecoverable")
  let healthy = "/ws/healthy"
  let broken = "/ws/broken"
  let assert Ok(_) = files.save(healthy, "fine")
  let assert Ok(_) = files.journal(broken, "2026-03-05", "edited")
  let assert Ok(_) = files.save(broken, "edited")
  let path = albedo_file.join(files.directory(broken), relative)
  let receipt = case failure {
    CorruptReceipt -> <<"corrupt">>
    EditedDuringImport ->
      files.encode_receipt(
        files.Pending([#(<<"k">>, <<"d">>)], <<"before">>, <<"after">>),
      )
  }
  let assert Ok(Nil) = albedo_file.write(path <> ".imports", receipt)
  let group = case linked {
    True -> [healthy, broken]
    False -> [broken]
  }
  let assert Error(_) = files.documents(group)
  assert albedo_file.read(path <> ".imports") == Ok(receipt)
  let assert Ok(text) = albedo_file.read(path)
  assert bit_array.to_string(text) |> result.map(string.trim) == Ok("edited")
}

/// A staged file past 1 MiB is refused by the bounded read, before the
/// snapshot is validated: a sparse 1 TiB staged file, which reading whole
/// cannot finish, gets the refusal a file one byte past the bound gets.
pub fn install_rejects_oversized_staged_file_test() -> Nil {
  use home <- with_home("albedo-mem-staged")
  let assert Ok(adapter) =
    sdk_extension.transfers([extension.extension()])
    |> list.find(fn(item) { item.name == "memory" })
  let install = fn(path) {
    adapter.install(
      transfer.Scope(home, ["s"], "/ws/target"),
      transfer.Origin("origin-daemon", "transfer-1", "/ws/source"),
      [transfer.Staged("memory/memory.md", path)],
    )
  }
  let over = albedo_file.join(home, "over.md")
  let assert Ok(Nil) =
    albedo_file.write(over, <<string.repeat("x", 1_048_577):utf8>>)
  let huge = albedo_file.join(home, "huge.md")
  let assert Ok(file) = open(huge, [Write, Raw])
  assert pwrite(file, 1_099_511_627_776, <<"x">>) == ok()
  assert close(file) == ok()
  let refused = install(over)
  let assert Error(_) = refused
  assert install(huge) == refused
}

fn with_home(prefix: String, run: fn(String) -> Nil) -> Nil {
  let previous = albedo_env.lookup("ALBEDO_HOME")
  let home = "/tmp/" <> prefix <> "-" <> ids.random_hex(8)
  let assert Ok(Nil) = albedo_file.ensure_directory(home)
  albedo_protect.finally(
    fn() {
      albedo_env.set("ALBEDO_HOME", home)
      run(home)
    },
    fn() {
      case previous {
        Some(prev) -> albedo_env.set("ALBEDO_HOME", prev)
        None -> albedo_env.unset("ALBEDO_HOME")
      }
      let _ = albedo_file.delete_tree(home)
      Nil
    },
  )
}

@external(erlang, "file", "make_symlink")
fn make_symlink(existing: String, new: String) -> dynamic.Dynamic

fn ok() -> dynamic.Dynamic {
  atom.to_dynamic(atom.create("ok"))
}

type FileMode {
  Write
  Raw
}

type Device

@external(erlang, "file", "open")
fn open(path: String, modes: List(FileMode)) -> Result(Device, dynamic.Dynamic)

@external(erlang, "file", "pwrite")
fn pwrite(file: Device, at: Int, bytes: BitArray) -> dynamic.Dynamic

@external(erlang, "file", "close")
fn close(file: Device) -> dynamic.Dynamic

/// Where a legacy directory that is a link points.
type LegacyLink {
  /// Another legacy directory under `memories`: an alias.
  AnotherLegacy
  /// Another workspace's hashed directory under `.v2`.
  IntoHashed
  /// A directory outside `memories`.
  OutsideMemories
  /// A directory directly under `memories` whose name no workspace's legacy
  /// slug can be.
  UnrelatedName
}

/// A legacy directory may be a link only to another legacy directory. A
/// link into `.v2` would let fallback recovery race writes to a hashed
/// directory under a different lock, and a link elsewhere, even to a
/// directory under `memories` that memory did not name, would adopt files
/// that are not this home's memory, so reads and writes through either are
/// refused and the directory linked to is left alone.
pub fn a_legacy_link_stays_among_the_legacy_directories_test() -> Nil {
  use link <- list.each([
    AnotherLegacy,
    IntoHashed,
    OutsideMemories,
    UnrelatedName,
  ])
  use home <- with_home("albedo-mem-legacy-link")
  let assert Ok(_) = files.save("/ws/other", "other")
  let real = albedo_file.join_all([home, "memories", "-ws-real"])
  let outside = albedo_file.join(home, "elsewhere")
  let unrelated = albedo_file.join_all([home, "memories", "old_notes"])
  list.each([real, outside, unrelated], fn(dir) {
    let assert Ok(Nil) = albedo_file.ensure_directory(dir)
    let assert Ok(Nil) =
      albedo_file.write(albedo_file.join(dir, "memory.md"), <<"linked":utf8>>)
  })
  let target = case link {
    AnotherLegacy -> real
    IntoHashed -> files.directory("/ws/other")
    OutsideMemories -> outside
    UnrelatedName -> unrelated
  }
  assert make_symlink(
      target,
      albedo_file.join_all([home, "memories", "-ws-linked"]),
    )
    == ok()
  let workspace = "/ws/linked"
  case link {
    AnotherLegacy -> {
      assert files.read(workspace) == Ok("linked")
      let assert Ok(_) = files.append(workspace, "note")
      assert files.read(workspace) == Ok("linked\nnote\n")
    }
    IntoHashed | OutsideMemories | UnrelatedName -> {
      let assert Error(_) = files.read(workspace)
      let assert Error(_) = files.append(workspace, "note")
      assert file_info.read(files.directory(workspace))
        == Error(file_info.Missing)
    }
  }
  assert files.read("/ws/other") == Ok("other")
  list.each([outside, unrelated], fn(dir) {
    assert albedo_file.read(albedo_file.join(dir, "memory.md"))
      == Ok(<<"linked":utf8>>)
  })
}

/// Regression: legacy `-ws-a`'s `journal` was a link to legacy `-ws-b`'s.
/// Reading or exporting `/ws/a` finished `-ws-b`'s pending journal import
/// under `-ws-a`'s lock, racing `/ws/b`'s adoption copy, which could then
/// pair the old journal day with its committed receipt and lose the
/// imported text. Reads through such a journal are refused, as adoption
/// refuses it, `-ws-b` keeps its files, and `/ws/b`'s own adoption carries
/// the pending import over.
pub fn a_legacy_journal_linked_to_another_directory_is_refused_test() -> Nil {
  use home <- with_home("albedo-mem-journal-link")
  let memories = albedo_file.join(home, "memories")
  let b = albedo_file.join(memories, "-ws-b")
  let day = albedo_file.join_all([b, "journal", "2026-01-01.md"])
  let sources = [#(<<"k">>, <<"d">>)]
  let pending =
    files.encode_receipt(files.Pending(sources, <<"old">>, <<"old imported">>))
  let assert Ok(Nil) = albedo_file.make_parent(day)
  let assert Ok(Nil) = albedo_file.write(day, <<"old">>)
  let assert Ok(Nil) = albedo_file.write(day <> ".imports", pending)
  let a = albedo_file.join(memories, "-ws-a")
  let assert Ok(Nil) = albedo_file.ensure_directory(a)
  assert make_symlink(
      albedo_file.join(b, "journal"),
      albedo_file.join(a, "journal"),
    )
    == ok()

  let assert Error(_) = files.read("/ws/a")
  let assert Error(_) = files.documents(["/ws/a"])
  let assert Error(_) = files.export_snapshot("/ws/a")
  let assert Error(_) = files.append("/ws/a", "note")
  assert albedo_file.read(day) == Ok(<<"old">>)
  assert albedo_file.read(day <> ".imports") == Ok(pending)

  let assert Ok(_) = files.append("/ws/b", "note")
  assert files.documents(["/ws/b"])
    == Ok(#(
      [
        #("/ws/b", "memory.md", "note\n"),
        #("/ws/b", "journal/2026-01-01.md", "old imported"),
      ],
      False,
    ))
  let adopted =
    albedo_file.join_all([files.directory("/ws/b"), "journal", "2026-01-01.md"])
  let assert Ok(receipt) = albedo_file.read(adopted <> ".imports")
  assert files.decode_receipt(receipt) == Ok(files.Done(sources))
}

/// Legacy entries adoption may meet, with names a case-folding file system
/// would treat as one: `#(relative path, bytes)`.
fn legacy_entries() -> List(#(String, BitArray)) {
  let done = fn(key) { files.encode_receipt(files.Done([#(key, <<"d">>)])) }
  [
    #("memory.md", <<"m">>),
    #("MEMORY.MD", <<"M">>),
    #("memory.md.imports", done(<<"k1">>)),
    #("Memory.md.imports", done(<<"k2">>)),
    #("journal/2026-01-01.md", <<"j1">>),
    #("journal/2026-01-01.MD", <<"J1">>),
    #("journal/2026-01-02.md.imports", done(<<"k3">>)),
    #("journal/2026-01-03.MD.imports", done(<<"k4">>)),
    #("journal/notes.md", <<"n">>),
    #(".transfers/" <> string.repeat("ab", 32), <<0:size(256)>>),
    #(".transfers/" <> string.repeat("CD", 32), <<1:size(256)>>),
  ]
}

/// Adoption copies the files reads look up, by the names reads look them
/// up under, and nothing else: whatever legacy entries exist, a read before
/// adoption and after it see the same memory and journal text, and each
/// file a reader opens (`memory.md`, the journal days a listing names
/// exactly, their receipts, and lowercase manifests) holds the same bytes
/// in the legacy and hashed directories.
///
/// The gate's file system is case-sensitive, so it cannot show that a
/// lookup of `memory.md` finds `MEMORY.MD`; on a case-folding one, this
/// same property fails if adoption matches listed names instead. What the
/// gate does show is that adoption finds the fixed names by lookup, not by
/// listing: when the legacy directory can be searched but not listed, reads
/// still find `memory.md` and so must adoption.
pub fn adoption_copies_the_files_reads_look_up_property_test() -> Nil {
  let generator =
    qcheck.tuple2(
      qcheck.fixed_length_list_from(
        qcheck.bool(),
        list.length(legacy_entries()),
      ),
      qcheck.bool(),
    )
  use #(present, unlisted) <- albedo_property.run(40, generator)
  use home <- with_home("albedo-mem-lookup")
  let workspace = "/ws/lookup"
  let legacy = albedo_file.join_all([home, "memories", "-ws-lookup"])
  let entries =
    list.zip(legacy_entries(), present)
    |> list.filter_map(fn(pair) {
      case pair.1 {
        True -> Ok(pair.0)
        False -> Error(Nil)
      }
    })
  let assert Ok(Nil) = albedo_file.ensure_directory(legacy)
  list.each(entries, fn(entry) {
    let path = albedo_file.join(legacy, entry.0)
    let assert Ok(Nil) = albedo_file.make_parent(path)
    let assert Ok(Nil) = albedo_file.write(path, entry.1)
  })
  // Days a reader finds: a listed `<date>.md` or `<date>.md.imports`.
  let days =
    file_info.list(albedo_file.join(legacy, "journal"))
    |> result.unwrap([])
    |> list.filter_map(fn(name) {
      case string.split_once(name, ".md") {
        Ok(#(day, "")) | Ok(#(day, ".imports")) if day != "notes" -> Ok(day)
        _ -> Error(Nil)
      }
    })
    |> list.unique
  let looked_up =
    ["memory.md", ..list.map(days, fn(day) { "journal/" <> day <> ".md" })]
    |> list.flat_map(fn(file) { [file, file <> ".imports"] })
    |> list.append([
      ".transfers/" <> string.repeat("ab", 32),
      ".transfers/" <> string.repeat("cd", 32),
    ])
  let mode = case unlisted {
    True -> 0o300
    False -> 0o700
  }
  let assert Ok(Nil) = albedo_file.change_mode(legacy, mode)
  albedo_protect.finally(
    fn() { adopt_and_compare(workspace, legacy, looked_up) },
    fn() { albedo_file.change_mode(legacy, 0o700) },
  )
}

/// Reads `workspace` from `legacy`, adopts it with a journal write, and
/// checks that reads and each file in `looked_up` agree before and after.
fn adopt_and_compare(
  workspace: String,
  legacy: String,
  looked_up: List(String),
) -> Nil {
  let assert Ok(#(before, False)) = files.documents([workspace])
  let assert Ok(_) = files.journal(workspace, "2026-02-02", "new")
  let hashed = files.directory(workspace)
  assert files.documents([workspace])
    == Ok(#(
      list.append(before, [#(workspace, "journal/2026-02-02.md", "new\n")]),
      False,
    ))
  list.each(looked_up, fn(relative) {
    assert albedo_file.read(albedo_file.join(hashed, relative))
      == albedo_file.read(albedo_file.join(legacy, relative))
  })
  let assert Ok(root) = file_info.list(hashed)
  let assert Ok(journal) = file_info.list(albedo_file.join(hashed, "journal"))
  let assert Ok(transfers) =
    file_info.list(albedo_file.join(hashed, ".transfers"))
  let copied =
    list.flatten([
      list.filter(root, fn(name) { name != "journal" && name != ".transfers" }),
      list.map(journal, fn(name) { "journal/" <> name }),
      list.map(transfers, fn(name) { ".transfers/" <> name }),
    ])
  list.each(copied, fn(relative) {
    assert list.contains(["journal/2026-02-02.md", ..looked_up], relative)
  })
}

/// The legacy lock is keyed by the directory's identity as it was looked at.
/// A directory replaced before the lock was granted is refused rather than
/// used under the old directory's lock.
pub fn a_legacy_directory_replaced_before_its_lock_is_refused_test() -> Nil {
  use home <- with_home("albedo-mem-legacy-swap")
  let legacy = albedo_file.join_all([home, "memories", "-ws-swap"])
  let assert Ok(Nil) = albedo_file.ensure_directory(legacy)
  let swap = fn() {
    let assert Ok(Nil) = albedo_file.move(legacy, legacy <> "-old")
    let assert Ok(Nil) = albedo_file.ensure_directory(legacy)
    Nil
  }
  let assert Error(_) =
    files.holding_legacy_racing(legacy, swap, fn() { Ok("ran") })
  assert files.holding_legacy(legacy, fn() { Ok("ran") }) == Ok("ran")
}

/// What a legacy directory holds besides `memory.md`.
type LegacyEntry {
  /// `memory.md.imports` is a directory.
  ReceiptDirectory
  /// A journal day is a link to `memory.md`, inside the legacy directory.
  JournalLinkInside
  /// A journal day is a link to a file outside the legacy directory.
  JournalLinkOutside
  /// `journal` itself is a link, to a directory inside the legacy one.
  JournalDirectoryLink
  /// A journal day one byte past 1 MiB.
  OversizedJournal
  /// A transfer manifest longer than a digest.
  OversizedManifest
  /// Files memory does not keep, left behind.
  Unrecognized
}

/// Adoption copies only the entries memory keeps, each a regular file within
/// its bound. A recognized entry that is a link, not a regular file, or too
/// large refuses the first write: no hashed directory appears and the legacy
/// directory keeps every byte. Entries memory does not keep are left behind.
pub fn adoption_copies_only_recognized_regular_entries_test() -> Nil {
  use entry <- list.each([
    ReceiptDirectory,
    JournalLinkInside,
    JournalLinkOutside,
    JournalDirectoryLink,
    OversizedJournal,
    OversizedManifest,
    Unrecognized,
  ])
  use home <- with_home("albedo-mem-legacy-entries")
  let workspace = "/ws/entries"
  let legacy = albedo_file.join_all([home, "memories", "-ws-entries"])
  let at = fn(relative) { albedo_file.join(legacy, relative) }
  let outside = albedo_file.join(home, "outside")
  let assert Ok(Nil) = albedo_file.ensure_directory(outside)
  let assert Ok(Nil) =
    albedo_file.write(albedo_file.join(outside, "2026-01-01.md"), <<"o">>)
  let assert Ok(Nil) = albedo_file.ensure_directory(legacy)
  let assert Ok(Nil) = albedo_file.write(at("memory.md"), <<"legacy":utf8>>)
  let day = "journal/2026-01-01.md"
  create_legacy_entry(entry, at, outside, day)
  let written = files.save(workspace, "saved")
  let adopted = file_info.read(files.directory(workspace))
  case entry {
    Unrecognized -> {
      let assert Ok(_) = written
      let assert Ok(_) = adopted
      let hashed = files.directory(workspace)
      assert file_info.read_link(albedo_file.join(hashed, "notes.txt"))
        == Error(file_info.Missing)
      assert file_info.read_link(albedo_file.join(hashed, "journal/readme"))
        == Error(file_info.Missing)
    }
    _ -> {
      let assert Error(_) = written
      assert adopted == Error(file_info.Missing)
    }
  }
  assert albedo_file.read(at("memory.md")) == Ok(<<"legacy":utf8>>)
}

fn create_legacy_entry(
  entry: LegacyEntry,
  at: fn(String) -> String,
  outside: String,
  day: String,
) -> Nil {
  case entry {
    ReceiptDirectory -> {
      let assert Ok(Nil) = albedo_file.ensure_directory(at("memory.md.imports"))
      Nil
    }
    JournalLinkInside -> {
      let assert Ok(Nil) = albedo_file.ensure_directory(at("journal"))
      assert make_symlink(at("memory.md"), at(day)) == ok()
    }
    JournalLinkOutside -> {
      let assert Ok(Nil) = albedo_file.ensure_directory(at("journal"))
      assert make_symlink(albedo_file.join(outside, "2026-01-01.md"), at(day))
        == ok()
    }
    JournalDirectoryLink -> {
      let assert Ok(Nil) =
        albedo_file.make_parent(at("old-journal/2026-01-01.md"))
      let assert Ok(Nil) =
        albedo_file.write(at("old-journal/2026-01-01.md"), <<"j">>)
      assert make_symlink(at("old-journal"), at("journal")) == ok()
    }
    OversizedJournal -> {
      let assert Ok(Nil) = albedo_file.make_parent(at(day))
      let assert Ok(Nil) =
        albedo_file.write(at(day), <<string.repeat("x", 1_048_577):utf8>>)
      Nil
    }
    OversizedManifest -> {
      let assert Ok(Nil) = albedo_file.ensure_directory(at(".transfers"))
      let assert Ok(Nil) =
        albedo_file.write(at(".transfers/" <> string.repeat("ab", 32)), <<
          0:size(
            8
            * 33
          ),
        >>)
      Nil
    }
    Unrecognized -> {
      let assert Ok(Nil) = albedo_file.write(at("notes.txt"), <<"n">>)
      let assert Ok(Nil) = albedo_file.make_parent(at("journal/readme"))
      let assert Ok(Nil) = albedo_file.write(at("journal/readme"), <<"r">>)
      Nil
    }
  }
}

/// An adoption interrupted before its rename leaves a stage behind. The next
/// adoption removes it and copies into a stage of its own, so nothing the
/// interrupted one wrote reaches the hashed directory.
pub fn an_abandoned_adoption_stage_is_discarded_test() -> Nil {
  use home <- with_home("albedo-mem-stage")
  let workspace = "/ws/staged"
  let legacy = albedo_file.join_all([home, "memories", "-ws-staged"])
  let assert Ok(Nil) = albedo_file.ensure_directory(legacy)
  let assert Ok(Nil) =
    albedo_file.write(albedo_file.join(legacy, "memory.md"), <<"legacy":utf8>>)
  let hashed = files.directory(workspace)
  let parent = albedo_file.dirname(hashed)
  let stage = hashed <> ".adopting-0"
  let assert Ok(Nil) =
    albedo_file.make_parent(albedo_file.join(stage, "journal/2026-01-09.md"))
  let assert Ok(Nil) =
    albedo_file.write(albedo_file.join(stage, "journal/2026-01-09.md"), <<
      "stale":utf8,
    >>)
  let assert Ok(_) = files.append(workspace, "note")
  assert files.documents([workspace])
    == Ok(#([#(workspace, "memory.md", "legacy\nnote\n")], False))
  let assert Ok(names) = file_info.list(parent)
  assert list.filter(names, string.contains(_, ".adopting-")) == []
}

/// What a pending receipt's payloads hold.
type PendingPayloads {
  /// `after` is not UTF-8.
  InvalidAfter
  /// `before` is not UTF-8.
  InvalidBefore
}

/// A pending receipt whose payload is not UTF-8 is refused: recovery never
/// writes text memory cannot read back, and the file and receipt stay as
/// they were.
pub fn a_pending_receipt_must_hold_utf8_payloads_test() -> Nil {
  use payloads <- list.each([InvalidAfter, InvalidBefore])
  use _home <- with_home("albedo-mem-utf8-receipt")
  let workspace = "/ws/utf8-receipt"
  let assert Ok(_) = files.save(workspace, "old")
  let memory = albedo_file.join(files.directory(workspace), "memory.md")
  let receipt =
    files.encode_receipt(case payloads {
      InvalidAfter -> files.Pending([#(<<"k">>, <<"d">>)], <<"old">>, <<0xff>>)
      InvalidBefore -> files.Pending([#(<<"k">>, <<"d">>)], <<0xff>>, <<"old">>)
    })
  let assert Ok(Nil) = albedo_file.write(memory <> ".imports", receipt)
  let assert Error(_) = files.decode_receipt(receipt)
  let assert Error(_) = files.read(workspace)
  assert albedo_file.read(memory) == Ok(<<"old":utf8>>)
  assert albedo_file.read(memory <> ".imports") == Ok(receipt)
}

pub fn revisions_guard_save_edit_and_restore_test() -> Nil {
  use _home <- with_home("albedo-mem-revisions")
  let workspace = "/ws/revisions"
  let assert Ok(first) = files.save_checked(workspace, "first", None)
  assert first.revision == files.revision_of("first")
  assert first.previous == files.revision_of("")
  let assert Ok(#(text, revision)) = files.read_versioned(workspace)
  assert text == "first"
  assert revision == first.revision

  // A stale revision refuses the write and leaves the file alone.
  let assert Error(stale) =
    files.save_checked(workspace, "second", Some("0000000000000000"))
  assert string.contains(stale, "memory changed since revision")
  assert files.read(workspace) == Ok("first")

  // A matching revision saves and keeps the old revision restorable.
  let assert Ok(second) =
    files.save_checked(workspace, "second", Some(first.revision))
  assert second.revision == files.revision_of("second")
  assert second.previous == first.revision
  assert files.read(workspace) == Ok("second")
  let assert Ok(restored) = files.restore(workspace, first.revision)
  assert restored.revision == first.revision
  assert restored.previous == second.revision
  assert files.read(workspace) == Ok("first")

  let assert Ok(edited) =
    files.edit(workspace, "first", "edited", Some(first.revision))
  assert edited.revision == files.revision_of("edited")
  assert edited.previous == first.revision
  assert files.read(workspace) == Ok("edited")
  let assert Error(missing) = files.edit(workspace, "nope", "x", None)
  assert string.contains(missing, "not found")
  let assert Error(ambiguous) = files.edit(workspace, "e", "x", None)
  assert string.contains(ambiguous, "matches 2 times")
  let assert Error(invalid) = files.restore(workspace, "../../etc/passwd")
  assert string.contains(invalid, "invalid memory revision")
  assert files.read(workspace) == Ok("edited")
}

pub fn append_keeps_revisions_and_truncated_markers_are_refused_test() -> Nil {
  use _home <- with_home("albedo-mem-marker")
  let workspace = "/ws/marker"
  let assert Ok(first) = files.save_checked(workspace, "real", None)
  let assert Ok(appended) = files.append_versioned(workspace, "note")
  assert appended.previous == first.revision
  assert files.read(workspace) == Ok("real\nnote\n")
  let assert Ok(restored) = files.restore(workspace, first.revision)
  assert restored.revision == first.revision
  assert files.read(workspace) == Ok("real")

  let assert Error(marker) =
    files.save(workspace, "real\n[truncated; raise max_chars to read more]")
  assert string.contains(marker, "truncated memory.read()")
  assert files.read(workspace) == Ok("real")
  let assert Error(edit_marker) =
    files.edit(
      workspace,
      "real",
      "[truncated; raise max_chars to read more]",
      None,
    )
  assert string.contains(edit_marker, "truncated memory.read()")
  assert files.read(workspace) == Ok("real")
}
