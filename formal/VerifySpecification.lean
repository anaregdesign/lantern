import Verify

open Lean Elab Command System

private def contractHeadings (content : String) : List String :=
  ((content.replace "\r\n" "\n").splitOn "\n").filterMap fun line =>
    if line.startsWith "## " && line != "## Verification" then
      some (line.drop 3).toString
    else none

private def git (args : Array String) : IO String := do
  let result ← IO.Process.output { cmd := "git", args }
  unless result.exitCode == 0 do
    throw (IO.userError s!"git {args.toList}: {result.stderr.trimAscii}")
  return result.stdout.trimAscii.toString

private def verificationNames (content : String) : Except String (List Name) := do
  let lines := (content.replace "\r\n" "\n").splitOn "\n"
  unless (lines.filter (· == "## Verification")).length == 1 do
    throw "expected one Verification section"
  let proofSection : List String := ((lines.dropWhile (· != "## Verification")).drop 1).takeWhile
    (fun line => !line.startsWith "# " && !line.startsWith "## ")
  if proofSection.any (fun line => ["```", "~~~", "<!--"].any
      (fun marker : String => line.trimAscii.toString.startsWith marker)) then
    throw "proof references must appear in prose"
  let references := proofSection.filter (·.startsWith "- `")
  if references.isEmpty then
    throw "expected proof references in verification bullets"
  let names ← references.flatMapM fun line => do
    let parts := (line.splitOn "`").drop 1
    let quoted := parts.zipIdx.filterMap fun (part, index) =>
      if index % 2 == 0 && part.startsWith "Lantern." then some part else none
    unless parts.length % 2 == 0 && !quoted.isEmpty &&
        !(parts.getLast?.getD "").trimAscii.toString.isEmpty do
      throw s!"invalid Lean proof reference: {line}"
    return quoted.map fun qualified => (qualified.splitOn ".").foldl Name.str .anonymous
  unless names.eraseDups == names do
    throw "duplicate proof reference"
  return names

private def reviewedFiles (file : FilePath) : IO (List (String × String)) := do
  let content ← IO.FS.readFile file
  let reviewed : Except String (List (String × String)) := do
    let object ← (← Json.parse content).getObj?
    object.toList.mapM fun (path, value) => do
      return (path, ← value.getStr?)
  match reviewed with
  | .ok entries => return entries
  | .error reason => throw (IO.userError s!"Invalid {file}: {reason}")

private partial def specificationFiles (directory : FilePath) (relative : String) : IO (List String) := do
  let mut paths := []
  for entry in ← directory.readDir do
    let path := relative ++ "/" ++ entry.fileName
    if ← entry.path.isDir then
      paths := paths ++ (← specificationFiles entry.path path)
    else if entry.path.extension == some "md" then
      paths := path :: paths
  return paths

run_cmd do
  let root := FilePath.mk (← liftIO (git #["rev-parse", "--show-toplevel"]))
  let contractPaths := "docs/specification.md" :: (← liftIO
    (specificationFiles (root / "docs" / "specification") "docs/specification"))
  let paths := contractPaths ++ ["docs/follow-up-acceptance.md"]
  let requirementSections := Lantern.Implementation.requirements.map
    Lantern.Implementation.Requirement.section
  for (path, _) in requirementSections do
    unless contractPaths.contains path do
      throwError "Implementation requirement refers to missing specification file: {path}"
  let reviewed ← liftIO (reviewedFiles (root / "formal" / "specification.json"))
  for (path, _) in reviewed do
    unless paths.contains path do
      throwError "Obsolete specification entry: {path}"
  let env ← getEnv
  let mut count : Nat := 0
  for path in paths do
    let some expected := reviewed.lookup path
      | throwError "Missing review entry for {path} in formal/specification.json"
    let content ← liftIO (IO.FS.readFile (root / path))
    if contractPaths.contains path then
      let headings := contractHeadings content
      unless headings.eraseDups == headings do
        throwError "{path}: duplicate contract heading"
      let planned := (requirementSections.filter (fun entry => entry.1 == path)).map Prod.snd
      for heading in headings do
        unless planned.contains heading do
          throwError "{path}: heading '{heading}' has no implementation requirement"
      for heading in planned do
        unless headings.contains heading do
          throwError "{path}: the implementation plan refers to missing heading '{heading}'"
    let references ← match verificationNames content with
      | .ok names => pure names
      | .error reason => throwError "{path}: {reason}"
    for name in references do
      let some (.thmInfo _) := env.find? name
        | throwError "{path}: {name} is not a theorem in the proof environment"
      let some index := env.getModuleIdxFor? name
        | throwError "{path}: theorem {name} has no imported module"
      unless Name.isPrefixOf `Lantern env.allImportedModuleNames[index.toNat]! do
        throwError "{path}: theorem {name} is outside the audited Lantern modules"
      count := count + 1
    let actual ← liftIO (git #["-C", root.toString, "hash-object", "--", path])
    unless actual == expected do
      throwError "{path} changed. Review its proof references and record {actual} in formal/specification.json."
  logInfo m!"Verified {count} proof references and {requirementSections.length} implementation requirements across {paths.length} specification files."
