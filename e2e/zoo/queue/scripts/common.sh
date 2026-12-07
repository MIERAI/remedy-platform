# x: expand a leading ~ (the paths in the queue config are written with ~)
x() { case "$1" in "~") echo "$HOME" ;; "~/"*) echo "$HOME/${1#\~/}" ;; *) echo "$1" ;; esac; }
