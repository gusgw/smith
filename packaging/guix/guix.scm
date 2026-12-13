;;; Installs smith with GNU Guix from its release package, on a machine whose
;;; own system runs systemd; Guix System does not, so smith cannot run there.
;;; make release puts this file in the package, with its version filled in.
;;; In the unpacked release folder:
;;;
;;;   guix package -f guix.scm
;;;
;;; then run sudo "$(command -v smith)" setup, and follow GUIDE.md from
;;; section 2. The programs are the release's own: they are static, so they
;;; need nothing from Guix, and building them in Guix would need every Go
;;; module and Rust crate packaged there, since Guix builds have no network.

(use-modules (guix packages)
             (guix gexp)
             (guix utils)
             (guix build-system copy)
             ((guix licenses) #:prefix license:))

(define version "@VERSION@")

(package
  (name "smith")
  (version version)
  (source (local-file (current-source-directory)
                      (string-append "smith-" version "-release")
                      #:recursive? #t))
  (build-system copy-build-system)
  (arguments
   (list
    #:install-plan
    #~'(("bin/" "lib/smith/")
        ("uninstall.sh" "lib/smith/")
        ("GUIDE.md" "share/doc/smith/")
        ("SECURITY-MODEL.md" "share/doc/smith/")
        ("CONFIGURATION.md" "share/doc/smith/")
        ("TROUBLESHOOTING.md" "share/doc/smith/")
        ("README.md" "share/doc/smith/")
        ("LICENSE" "share/doc/smith/"))
    #:phases
    #~(modify-phases %standard-phases
        ;; The programs are installed exactly as released.
        (delete 'strip)
        (add-after 'install 'link-command
          (lambda _
            (mkdir-p (string-append #$output "/bin"))
            (symlink (string-append #$output "/lib/smith/smith")
                     (string-append #$output "/bin/smith")))))))
  (supported-systems '("x86_64-linux"))
  (home-page #f)
  (synopsis "Coding agents in containers, controlled from Element through Matrix")
  (description
   "smith runs coding agents in systemd-nspawn containers and lets their owner
talk to them from Element, through end-to-end encrypted Matrix rooms.  Each
agent can use only what its owner grants at the terminal.  It needs a system
that runs systemd, so it cannot run on Guix System.")
  (license license:expat))
