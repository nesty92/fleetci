skip = File.readlines('/ad/skiprb', chomp: true)
RSpec.configure { |c| c.filter_run_excluding(full_description: ->(_){false}); c.define_derived_metadata { |m| m[:fleetci_skip]=true if skip.include?("#{m[:file_path]} #{m[:full_description]}") }; c.filter_run_excluding fleetci_skip: true }
